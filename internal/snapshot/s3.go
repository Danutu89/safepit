package snapshot

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// S3Config configures the S3 backend (cloud and multi-VPS deployments).
type S3Config struct {
	Endpoint  string // e.g. https://s3.eu-central-1.amazonaws.com or MinIO
	Bucket    string
	Prefix    string
	Region    string
	AccessKey string
	SecretKey string
	// CacheDir is the node-local disk cache blobs are pulled into before a
	// restore (Firecracker maps memory files from local disk).
	CacheDir string
	// PartSize is the single-PUT limit and multipart chunk size (default
	// 64 MiB).
	PartSize int64
	// CacheMaxBytes bounds what the disk cache takes on the disk (holes don't
	// count); least-recently-used files are evicted above it (0 = unlimited;
	// Open sets a share of the disk).
	CacheMaxBytes int64
	// PathStyle uses path-style URLs (bucket in the path). It defaults to
	// true when neither PathStyle nor VirtualHost is set (MinIO-compatible).
	PathStyle bool
	// VirtualHost forces virtual-hosted-style (bucket.host) URLs, used for
	// the DSN option path_style=false.
	VirtualHost bool
	// BlockSize is the block of files stored with PutBlocks (default
	// DefaultBlockSize, 1 MiB; a multiple of 4 KiB up to 64 MiB).
	BlockSize int64
	// PackSize is the size of the packs that new blocks are stored in (default
	// DefaultPackSize, 8 MiB; from 1 to 64 MiB). Below 0 every block is an
	// object, as nodes from before packs need it.
	PackSize int64
	// Parallel is how many blocks of a file are hashed and sent at once
	// (default DefaultParallel).
	Parallel int
	// Workers is how many downloads of blocks or packs this node has under way
	// at once, for all the files it restores (default DefaultWorkers).
	Workers int
	// NoLazyMemory has OpenPaged refuse: memory is there before a guest runs.
	NoLazyMemory bool
}

// S3 stores snapshots in an S3-compatible bucket using AWS Signature V4
// signed with the standard library only. Large objects are uploaded with
// multipart uploads; LocalPath keeps a bounded LRU disk cache.
type S3 struct {
	Config S3Config

	endpoint *url.URL
	client   *http.Client

	// stall is how long a request may go without any progress; retryWait is
	// the pause before the first retry, doubled at each one.
	stall     time.Duration
	retryWait time.Duration

	cacheMu  sync.Mutex
	cacheUse map[string]int64
	// cacheVer is the ETag of each cached file. Files of an earlier process
	// have none and are downloaded again.
	cacheVer  map[string]string
	downloads map[string]*downloadCall
	// cacheSize is the size of each cached file of a block list.
	cacheSize map[string]int64

	spaceMu sync.Mutex
	spaces  map[string]*spaceLock

	baseMu     sync.Mutex
	baseImages map[string]*baseImage
	baseHints  []string

	pool *fetchPool
	bufs sync.Pool // of *fetchBuffer
}

type downloadCall struct {
	done chan struct{}
	err  error
}

// NewS3 returns an S3 backend. It does not contact the network.
func NewS3(cfg S3Config) *S3 {
	cfg.Prefix = strings.Trim(cfg.Prefix, "/")
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PartSize <= 0 {
		cfg.PartSize = 64 << 20
	}
	ep := cfg.Endpoint
	if ep == "" {
		if cfg.Region == "us-east-1" {
			ep = "https://s3.amazonaws.com"
		} else {
			ep = "https://s3." + cfg.Region + ".amazonaws.com"
		}
	}
	u, err := url.Parse(ep)
	if err != nil || u.Scheme == "" || u.Host == "" {
		// Keep a sentinel invalid URL: operations fail with a clear error.
		u = &url.URL{Scheme: "invalid", Host: "invalid"}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	workers := cmp.Or(max(cfg.Workers, 0), DefaultWorkers)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// By default only two connections outlive their request, and the others are
	// made again, TLS and all, for the next one.
	transport.MaxIdleConnsPerHost = workers + workers/8 + DefaultParallel
	transport.MaxIdleConns = max(transport.MaxIdleConns, transport.MaxIdleConnsPerHost)
	return &S3{
		Config:   cfg,
		pool:     newFetchPool(workers),
		endpoint: u,
		client: &http.Client{
			Transport: transport,
			// A redirect would send a sandbox's memory to whatever host the
			// answer names, over http too: it is an error like any other.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		stall:     2 * time.Minute,
		retryWait: 200 * time.Millisecond,
		cacheUse:  map[string]int64{},
		cacheVer:  map[string]string{},
		downloads: map[string]*downloadCall{},

		cacheSize:  map[string]int64{},
		spaces:     map[string]*spaceLock{},
		baseImages: map[string]*baseImage{},
	}
}

// Shared implements SharedReporter: S3 is reachable from every node.
func (s *S3) Shared() bool { return true }

func (s *S3) pathStyle() bool {
	if s.Config.PathStyle {
		return true
	}
	return !s.Config.VirtualHost
}

func cleanObjectKey(key string) (string, error) {
	if strings.Contains(key, "\x00") {
		return "", fmt.Errorf("snapshot: bad key %q", key)
	}
	clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+key)), "/")
	if clean == "" || clean == "." {
		return "", fmt.Errorf("snapshot: bad key %q", key)
	}
	return clean, nil
}

func (s *S3) fullKey(key string) (string, error) {
	k, err := cleanObjectKey(key)
	if err != nil {
		return "", err
	}
	if s.Config.Prefix != "" {
		return s.Config.Prefix + "/" + k, nil
	}
	return k, nil
}

func (s *S3) objectURL(key string, q url.Values) (*url.URL, error) {
	full, err := s.fullKey(key)
	if err != nil {
		return nil, err
	}
	return s.urlForPath(full, q), nil
}

func (s *S3) bucketURL(q url.Values) *url.URL { return s.urlForPath("", q) }

func (s *S3) urlForPath(objectKey string, q url.Values) *url.URL {
	u := *s.endpoint
	if s.pathStyle() {
		p := s.endpoint.Path + "/" + s.Config.Bucket + "/" + objectKey
		u.Path = p
		u.RawPath = awsURIEncode(p, false)
	} else {
		u.Host = s.Config.Bucket + "." + s.endpoint.Host
		p := s.endpoint.Path + "/" + objectKey
		u.Path = p
		u.RawPath = awsURIEncode(p, false)
	}
	if q != nil {
		u.RawQuery = awsQueryURL(q)
		u.ForceQuery = false
	} else {
		u.RawQuery = ""
	}
	return &u
}

// sendAttempts bounds how often one request is sent to a busy or
// unreachable endpoint.
const sendAttempts = 5

// send signs and sends a request, trying again when the endpoint is busy or
// the connection fails.
func (s *S3) send(ctx context.Context, method string, u *url.URL, body []byte, headers map[string]string) (*http.Response, error) {
	return s.sendChunks(ctx, method, u, chunks{body}, headers)
}

func (s *S3) sendChunks(ctx context.Context, method string, u *url.URL, body chunks, headers map[string]string) (*http.Response, error) {
	if u.Scheme == "invalid" {
		return nil, errors.New("snapshot/s3: bad endpoint URL")
	}
	wait := s.retryWait
	for attempt := 1; ; attempt++ {
		resp, err := s.sendChunksOnce(ctx, method, u, body, headers)
		if attempt == sendAttempts || !worthRetrying(ctx, resp, err) {
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func worthRetrying(ctx context.Context, resp *http.Response, err error) bool {
	if err != nil {
		// A stalled request already took its time.
		return ctx.Err() == nil && !errors.Is(err, errStalled)
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// sendOnce is send without another try.
func (s *S3) sendOnce(ctx context.Context, method string, u *url.URL, body []byte, headers map[string]string) (*http.Response, error) {
	return s.sendChunksOnce(ctx, method, u, chunks{body}, headers)
}

func (s *S3) sendChunksOnce(ctx context.Context, method string, u *url.URL, body chunks, headers map[string]string) (*http.Response, error) {
	ctx, watch := newStallWatch(ctx, s.stall)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		watch.close()
		return nil, err
	}
	payloadHash := emptySHA256
	if size := body.size(); size > 0 {
		payloadHash = unsignedPayload
		req.ContentLength = size
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(&progressReader{r: body.reader(), watch: watch}), nil
		}
		req.Body, _ = req.GetBody()
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Host = u.Host
	signV4(req, payloadHash, s.Config.Region, s.Config.AccessKey, s.Config.SecretKey, time.Now())
	resp, err := s.client.Do(req)
	watch.pause()
	if err != nil {
		err = watch.explain(err)
		watch.close()
		return nil, err
	}
	resp.Body = &watchedBody{rc: resp.Body, watch: watch, partial: resp.StatusCode == http.StatusPartialContent}
	return resp, nil
}

type s3ErrorXML struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func s3HTTPError(op string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e s3ErrorXML
	msg := strings.TrimSpace(string(b))
	if xml.Unmarshal(b, &e) == nil && (e.Code != "" || e.Message != "") {
		msg = e.Code
		if e.Message != "" {
			msg += ": " + e.Message
		}
	}
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("snapshot/s3: %s: http %d: %s", op, resp.StatusCode, msg)
}

// Put stores key from r. Bodies up to PartSize use a single PUT; larger
// bodies use a multipart upload (Create/UploadPart/Complete, Abort on error).
func (s *S3) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	defer s.dropCached(key)
	size := 0
	if l, ok := r.(interface{ Len() int }); ok { // bytes.Reader and the like
		size = l.Len()
	}
	br := bufio.NewReader(r)
	first, complete, err := readUpTo(br, s.Config.PartSize, size)
	if err != nil {
		return 0, err
	}
	if complete {
		u, err := s.objectURL(key, nil)
		if err != nil {
			return 0, err
		}
		resp, err := s.sendChunks(ctx, http.MethodPut, u, first, nil)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return 0, s3HTTPError("put "+key, resp)
		}
		io.Copy(io.Discard, resp.Body)
		return first.size(), nil
	}
	return s.multipartPut(ctx, key, first, br)
}

// chunks is the body of a request, in pieces.
type chunks [][]byte

func (c chunks) size() (n int64) {
	for _, b := range c {
		n += int64(len(b))
	}
	return n
}

func (c chunks) reader() io.Reader {
	if len(c) == 1 {
		return bytes.NewReader(c[0])
	}
	rs := make([]io.Reader, len(c))
	for i, b := range c {
		rs[i] = bytes.NewReader(b)
	}
	return io.MultiReader(rs...)
}

// firstChunk is what readUpTo allocates for a body of unknown size.
const firstChunk = 64 << 10

// readUpTo reads up to n bytes, of which the caller expects size (0: it can't
// tell). complete is true when the reader ended at or before n bytes (so the
// whole body fits in a single PUT).
//
// Most bodies are a manifest or a list, far below n. So the memory follows what
// was read: each chunk is as large as all before it, which are not copied, and
// together they never take more than n.
func readUpTo(br *bufio.Reader, n int64, size int) (body chunks, complete bool, err error) {
	if n <= 0 {
		n = 64 << 20
	}
	next := int64(size)
	if next <= 0 {
		next = firstChunk
	}
	for total := int64(0); ; next = max(total, firstChunk) {
		// Is there more? Only the end of the reader makes a body complete.
		if _, err := br.Peek(1); err == io.EOF {
			return body, true, nil
		} else if err != nil {
			return nil, false, err
		}
		if total == n {
			return body, false, nil
		}
		buf := make([]byte, min(next, n-total))
		got := 0
		for got < len(buf) && err == nil {
			var m int
			m, err = br.Read(buf[got:])
			got += m
		}
		body = append(body, buf[:got])
		total += int64(got)
		if err == io.EOF {
			return body, true, nil
		} else if err != nil {
			return nil, false, err
		}
	}
}

func (s *S3) multipartPut(ctx context.Context, key string, first chunks, br *bufio.Reader) (int64, error) {
	u, err := s.objectURL(key, url.Values{"uploads": {""}})
	if err != nil {
		return 0, err
	}
	resp, err := s.send(ctx, http.MethodPost, u, nil, nil)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := s3HTTPError("create multipart "+key, resp)
		resp.Body.Close()
		return 0, err
	}
	var initRes struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		UploadID string   `xml:"UploadId"`
	}
	derr := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&initRes)
	resp.Body.Close()
	if derr != nil || initRes.UploadID == "" {
		return 0, fmt.Errorf("snapshot/s3: create multipart %s: missing upload id", key)
	}
	uploadID := initRes.UploadID
	abort := func() {
		actx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		au, err := s.objectURL(key, url.Values{"uploadId": {uploadID}})
		if err != nil {
			return
		}
		if aresp, err := s.send(actx, http.MethodDelete, au, nil, nil); err == nil {
			aresp.Body.Close()
		}
	}

	type part struct {
		Number int
		ETag   string
	}
	var parts []part
	var total int64
	data := first
	for num := 1; ; num++ {
		if num > 10000 {
			abort()
			return 0, errors.New("snapshot/s3: too many multipart parts (max 10000)")
		}
		pu, err := s.objectURL(key, url.Values{
			"partNumber": {fmt.Sprint(num)},
			"uploadId":   {uploadID},
		})
		if err != nil {
			abort()
			return 0, err
		}
		presp, err := s.sendChunks(ctx, http.MethodPut, pu, data, nil)
		if err != nil {
			abort()
			return 0, err
		}
		if presp.StatusCode < 200 || presp.StatusCode >= 300 {
			err := s3HTTPError("upload part", presp)
			presp.Body.Close()
			abort()
			return 0, err
		}
		etag := presp.Header.Get("ETag")
		io.Copy(io.Discard, presp.Body)
		presp.Body.Close()
		if etag == "" {
			abort()
			return 0, errors.New("snapshot/s3: upload part: missing ETag")
		}
		parts = append(parts, part{Number: num, ETag: etag})
		total += data.size()
		var complete bool
		data, complete, err = readUpTo(br, s.Config.PartSize, 0)
		if err != nil {
			abort()
			return 0, err
		}
		if complete {
			if data.size() > 0 {
				continue
			}
			break
		}
	}
	var body bytes.Buffer
	body.WriteString("<CompleteMultipartUpload>")
	for _, p := range parts {
		fmt.Fprintf(&body, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", p.Number, xmlEscape(p.ETag))
	}
	body.WriteString("</CompleteMultipartUpload>")
	cu, err := s.objectURL(key, url.Values{"uploadId": {uploadID}})
	if err != nil {
		abort()
		return 0, err
	}
	cresp, err := s.send(ctx, http.MethodPost, cu, body.Bytes(), map[string]string{"Content-Type": "application/xml"})
	if err != nil {
		abort()
		return 0, err
	}
	defer cresp.Body.Close()
	if cresp.StatusCode < 200 || cresp.StatusCode >= 300 {
		err := s3HTTPError("complete multipart "+key, cresp)
		abort()
		return 0, err
	}
	// S3 can report an error inside a 200 CompleteMultipartUpload response.
	if err := completeError(cresp.Body); err != nil {
		abort()
		return 0, fmt.Errorf("snapshot/s3: complete multipart %s: %w", key, err)
	}
	return total, nil
}

// completeError reads the body of a 200 CompleteMultipartUpload answer and
// returns nil only when it says that the object was stored.
func completeError(r io.Reader) error {
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return err
	}
	var root struct {
		XMLName xml.Name
		s3ErrorXML
	}
	if err := xml.Unmarshal(b, &root); err != nil {
		return fmt.Errorf("unreadable answer: %w", err)
	}
	if root.XMLName.Local != "CompleteMultipartUploadResult" {
		return fmt.Errorf("%s: %s: %s", root.XMLName.Local, root.Code, root.Message)
	}
	return nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Get returns the object under key; for a block list, the file it describes.
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if isBlocksKey(key) {
		return s.getBlocks(ctx, key, nil)
	}
	rc, _, err := s.get(ctx, key)
	return rc, err
}

// get also returns the object's ETag.
func (s *S3) get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	return s.getHeaders(ctx, key, nil)
}

// getRange returns n bytes of an object from off, or fewer where it ends.
func (s *S3) getRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	rc, _, err := s.getHeaders(ctx, key, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+n-1)})
	if err != nil {
		return nil, err
	}
	if b, ok := rc.(*watchedBody); ok && !b.partial {
		// An endpoint may answer with all of it.
		if _, err := io.CopyN(io.Discard, rc, off); err != nil {
			rc.Close()
			return nil, fmt.Errorf("snapshot/s3: get %s: %w", key, err)
		}
	}
	return rc, nil
}

func (s *S3) getHeaders(ctx context.Context, key string, headers map[string]string) (io.ReadCloser, string, error) {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := s.send(ctx, http.MethodGet, u, nil, headers)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, "", ErrNotFound
	}
	if resp.StatusCode != http.StatusOK && (resp.StatusCode != http.StatusPartialContent || headers["Range"] == "") { // 206 is a part of the object
		err := s3HTTPError("get "+key, resp)
		resp.Body.Close()
		return nil, "", err
	}
	// The version in the status line is only what the server wrote: HTTP/2
	// is what TLS negotiated.
	h2 := resp.TLS != nil && resp.TLS.NegotiatedProtocol == "h2"
	if resp.ContentLength < 0 && !h2 && len(resp.TransferEncoding) == 0 && !resp.Uncompressed {
		// Such a body ends when the connection does: half of a sandbox's
		// memory would look like all of it.
		resp.Body.Close()
		return nil, "", fmt.Errorf("snapshot/s3: get %s: answer without a length", key)
	}
	return resp.Body, resp.Header.Get("ETag"), nil
}

func (s *S3) Stat(ctx context.Context, key string) (Info, error) {
	info, _, err := s.stat(ctx, key)
	return info, err
}

// stat also returns the object's ETag.
func (s *S3) stat(ctx context.Context, key string) (Info, string, error) {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return Info{}, "", err
	}
	resp, err := s.send(ctx, http.MethodHead, u, nil, nil)
	if err != nil {
		return Info{}, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Info{}, "", ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Info{}, "", s3HTTPError("stat "+key, resp)
	}
	info := Info{Key: key, Size: resp.ContentLength}
	if info.Size < 0 {
		info.Size = 0
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			info.ModTime = t.UTC()
		}
	}
	return info, resp.Header.Get("ETag"), nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	defer s.dropCached(key)
	u, err := s.objectURL(key, nil)
	if err != nil {
		return err
	}
	resp, err := s.send(ctx, http.MethodDelete, u, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3HTTPError("delete "+key, resp)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// List returns the objects under prefix. DeleteSnapshotPrefix deletes what it
// returns, so an answer about other objects is an error.
func (s *S3) List(ctx context.Context, prefix string) ([]Info, error) {
	var out []Info
	if err := s.walk(ctx, prefix, func(in Info) { out = append(out, in) }); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// s3Page is one answer of ListObjectsV2.
type s3Page struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

func (s *S3) listPage(ctx context.Context, q url.Values) (*s3Page, error) {
	resp, err := s.send(ctx, http.MethodGet, s.bucketURL(q), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, s3HTTPError("list", resp)
	}
	var res s3Page
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&res); err != nil {
		return nil, fmt.Errorf("snapshot/s3: list: %w", err)
	}
	return &res, nil
}

// walk calls fn for each object under prefix, a page at a time: a bucket may
// have millions.
func (s *S3) walk(ctx context.Context, prefix string, fn func(Info)) error {
	base := s.Config.Prefix
	fullPrefix := base
	if base != "" {
		fullPrefix += "/"
	}
	fullPrefix += strings.TrimPrefix(prefix, "/")
	token := ""
	seen := map[string]bool{}
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {fullPrefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		res, err := s.listPage(ctx, q)
		if err != nil {
			return err
		}
		for _, c := range res.Contents {
			k := c.Key
			if !strings.HasPrefix(k, fullPrefix) || c.Size < 0 {
				return fmt.Errorf("snapshot/s3: list %q: unexpected object %q, size %d", fullPrefix, k, c.Size)
			}
			if base != "" {
				k = strings.TrimPrefix(k, base+"/")
			}
			if clean, err := cleanObjectKey(k); err != nil || clean != k {
				// Not written by a store (a "directory" made in a bucket
				// browser, "a/../b"): under this key the other calls would
				// use another object.
				continue
			}
			mt, _ := time.Parse(time.RFC3339, c.LastModified)
			fn(Info{Key: k, Size: c.Size, ModTime: mt.UTC()})
		}
		if !res.IsTruncated {
			break
		}
		if res.NextContinuationToken == "" || seen[res.NextContinuationToken] {
			return errors.New("snapshot/s3: list: truncated without a usable continuation token")
		}
		seen[res.NextContinuationToken] = true
		token = res.NextContinuationToken
	}
	return nil
}

var (
	_ SnapshotStore = (*S3)(nil)
	_ SnapshotStore = (*Disk)(nil)
)

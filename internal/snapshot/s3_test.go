package snapshot

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSignV4PublishedGetObjectVector checks the signer against AWS's
// published S3 "Example: GET Object" vector (AKIAIOSFODNN7EXAMPLE,
// examplebucket, 20130524T000000Z, Range: bytes=0-9).
func TestSignV4PublishedGetObjectVector(t *testing.T) {
	req, err := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	signV4(req, emptySHA256, "us-east-1", "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	const want = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date," +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization:\n got %s\nwant %s", got, want)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != emptySHA256 {
		t.Fatalf("X-Amz-Content-Sha256 = %q", got)
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20130524T000000Z" {
		t.Fatalf("X-Amz-Date = %q", got)
	}
}

func TestCanonicalQueryOrdering(t *testing.T) {
	q := map[string][]string{
		"prefix":         {"J"},
		"max-keys":       {"2"},
		"empty":          {""},
		"continuation-x": {"a b+c"},
	}
	if got := awsQueryURL(q); got != "continuation-x=a%20b%2Bc&empty=&max-keys=2&prefix=J" {
		t.Fatalf("canonical query = %q", got)
	}
	if got := canonicalQuery(map[string][]string{"uploads": {""}}); got != "uploads=" {
		t.Fatalf("uploads query = %q", got)
	}
}

// ---- in-process fake S3 ----

type fakeObject struct {
	data []byte
	mod  time.Time
}

type fakeUpload struct {
	parts map[int][]byte
}

type fakeS3 struct {
	t        *testing.T
	endpoint string
	access   string
	secret   string
	region   string
	bucket   string

	mu            sync.Mutex
	objects       map[string]fakeObject
	uploads       map[string]*fakeUpload
	nextUpload    int
	completed     int
	aborted       int
	partCount     map[string]int
	badSignatures int
	gets          map[string]int
	listPageSize  int
	failPart      int
	getDelay      time.Duration
	// noRanges answers a request for a range with the whole object.
	noRanges bool
	// busy answers that many requests with 503 before serving again.
	busy int
	// completeAnswer replaces the body of the 200 answer to a complete.
	completeAnswer string
	// putBytes and puts count the bodies of single PUTs; inflight and
	// maxInflight how many were sent at once.
	putBytes    int64
	puts        map[string]int
	inflight    int
	maxInflight int
	putDelay    time.Duration
	// discard keeps no bytes: objects are empty (for measuring uploads).
	discard bool
	// hook runs before each request is served.
	hook func(method, key string)
	// bulk, when set, answers a DeleteObjects in place of the bucket.
	// keep has the keys that no request deletes.
	bulk func(w http.ResponseWriter, r *http.Request, keys []string)
	keep map[string]bool
}

func fakeETag(data []byte) string { return fmt.Sprintf(`"%x"`, sha256.Sum256(data)) }

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{
		t: t, access: "TESTACCESSKEY", secret: "test-secret-key-do-not-leak", region: "us-east-1", bucket: "bucket",
		objects: map[string]fakeObject{}, uploads: map[string]*fakeUpload{},
		partCount: map[string]int{}, gets: map[string]int{}, puts: map[string]int{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.endpoint = srv.URL
	return f
}

func (f *fakeS3) verify(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return false
	}
	amzDate := r.Header.Get("X-Amz-Date")
	ts, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return false
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	vr, err := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	if err != nil {
		return false
	}
	for k, vs := range r.Header {
		if strings.EqualFold(k, "Authorization") {
			continue
		}
		for _, v := range vs {
			vr.Header.Add(k, v)
		}
	}
	vr.Host = r.Host
	// Recompute with the same signing code and compare the whole header.
	signV4(vr, payloadHash, f.region, f.access, f.secret, ts)
	return subtle.ConstantTimeCompare([]byte(vr.Header.Get("Authorization")), []byte(auth)) == 1
}

func (f *fakeS3) reject(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.badSignatures++
	f.mu.Unlock()
	w.WriteHeader(http.StatusForbidden)
	io.WriteString(w, `<Error><Code>SignatureDoesNotMatch</Code><Message>bad signature</Message></Error>`)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !f.verify(r) {
		f.reject(w, r)
		return
	}
	f.mu.Lock()
	busy := f.busy > 0
	if busy {
		f.busy--
	}
	f.mu.Unlock()
	if busy {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `<Error><Code>SlowDown</Code><Message>Please reduce your request rate.</Message></Error>`)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, ok := strings.Cut(path, "/")
	if !ok || bucket != f.bucket {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		hook(r.Method, key)
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		f.list(w, r, q.Get("prefix"), q.Get("continuation-token"), q.Get("delimiter"))
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.mu.Lock()
		f.nextUpload++
		id := fmt.Sprintf("upload-%d", f.nextUpload)
		f.uploads[id] = &fakeUpload{parts: map[int][]byte{}}
		f.mu.Unlock()
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`,
			f.bucket, key, id)
	case r.Method == http.MethodPost && q.Has("delete"):
		f.deleteObjects(w, r)
	case r.Method == http.MethodPut && q.Get("uploadId") != "":
		f.uploadPart(w, r, q.Get("uploadId"))
	case r.Method == http.MethodPost && q.Get("uploadId") != "":
		f.completeNow(w, r, q.Get("uploadId"), key)
	case r.Method == http.MethodDelete && q.Get("uploadId") != "":
		f.mu.Lock()
		delete(f.uploads, q.Get("uploadId"))
		f.aborted++
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.mu.Lock()
		f.inflight++
		f.maxInflight = max(f.maxInflight, f.inflight)
		delay := f.putDelay
		f.mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		if delay > 0 {
			time.Sleep(delay)
		}
		if sum := r.Header.Get("Content-Md5"); sum != "" {
			if got := md5.Sum(b); base64.StdEncoding.EncodeToString(got[:]) != sum {
				f.mu.Lock()
				f.inflight--
				f.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `<Error><Code>BadDigest</Code><Message>md5</Message></Error>`)
				return
			}
		}
		f.mu.Lock()
		f.inflight--
		f.putBytes += int64(len(b))
		if f.discard {
			b = nil
		}
		f.objects[key] = fakeObject{data: b, mod: time.Now().UTC()}
		f.puts[key]++
		f.mu.Unlock()
		w.Header().Set("ETag", fakeETag(b))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		f.mu.Lock()
		obj, ok := f.objects[key]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.mod.Format(http.TimeFormat))
		w.Header().Set("ETag", fakeETag(obj.data))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet:
		f.mu.Lock()
		f.gets[key]++
		obj, ok := f.objects[key]
		delay := f.getDelay
		f.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`)
			return
		}
		w.Header().Set("ETag", fakeETag(obj.data))
		if from, to, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"); ok && !f.noRanges {
			a, _ := strconv.Atoi(from)
			z, _ := strconv.Atoi(to)
			if z = min(z+1, len(obj.data)); a >= z {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(z-a))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(obj.data[a:z])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Write(obj.data)
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		kept := f.keep[key]
		if !kept {
			delete(f.objects, key)
		}
		f.mu.Unlock()
		if kept {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>kept</Message></Error>`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (f *fakeS3) deleteObjects(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var req struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Delete"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	sum := md5.Sum(b)
	if err := xml.Unmarshal(b, &req); err != nil || len(req.Objects) == 0 || len(req.Objects) > 1000 ||
		r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `<Error><Code>MalformedXML</Code><Message>bad delete</Message></Error>`)
		return
	}
	keys := make([]string, len(req.Objects))
	for i, o := range req.Objects {
		keys[i] = o.Key
	}
	f.mu.Lock()
	bulk := f.bulk
	f.mu.Unlock()
	if bulk != nil {
		bulk(w, r, keys)
		return
	}
	f.answerDelete(w, keys)
}

// answerDelete deletes the keys, but for those of keep, as S3 does.
func (f *fakeS3) answerDelete(w io.Writer, keys []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	for _, k := range keys {
		var esc strings.Builder
		xml.EscapeText(&esc, []byte(k))
		if f.keep[k] {
			fmt.Fprintf(w, `<Error><Key>%s</Key><Code>AccessDenied</Code><Message>kept</Message></Error>`, esc.String())
			continue
		}
		delete(f.objects, k)
		fmt.Fprintf(w, `<Deleted><Key>%s</Key></Deleted>`, esc.String())
	}
	io.WriteString(w, `</DeleteResult>`)
}

func (f *fakeS3) uploadPart(w http.ResponseWriter, r *http.Request, id string) {
	part, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
	f.mu.Lock()
	fail := f.failPart
	f.mu.Unlock()
	if fail > 0 && part == fail {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `<Error><Code>InternalError</Code><Message>boom</Message></Error>`)
		_, _ = io.Copy(io.Discard, r.Body)
		return
	}
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	if f.discard {
		b = nil
	}
	up := f.uploads[id]
	if up != nil {
		up.parts[part] = b
	}
	f.mu.Unlock()
	if up == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"etag-part-%d"`, part))
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) completeNow(w http.ResponseWriter, r *http.Request, id, key string) {
	b, _ := io.ReadAll(r.Body)
	var req struct {
		Parts []struct {
			Number int    `xml:"PartNumber"`
			ETag   string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(b, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	up := f.uploads[id]
	if up == nil {
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var data bytes.Buffer
	for i, p := range req.Parts {
		if p.Number != i+1 {
			f.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantETag := fmt.Sprintf(`"etag-part-%d"`, p.Number)
		if p.ETag != wantETag {
			f.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if data.Len() == 0 && p.Number == 1 {
			f.partCount[key] = 0
		}
		data.Write(up.parts[p.Number])
	}
	if f.completeAnswer != "" {
		answer := f.completeAnswer
		f.mu.Unlock()
		io.WriteString(w, answer)
		return
	}
	f.objects[key] = fakeObject{data: data.Bytes(), mod: time.Now().UTC()}
	delete(f.uploads, id)
	f.partCount[key] = len(req.Parts)
	f.completed++
	f.mu.Unlock()
	fmt.Fprintf(w, `<CompleteMultipartUploadResult><Key>%s</Key><ETag>"etag-final"</ETag></CompleteMultipartUploadResult>`, key)
}

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request, prefix, token, delimiter string) {
	f.mu.Lock()
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			if dir, _, ok := strings.Cut(k[len(prefix):], delimiter); delimiter != "" && ok {
				if k = prefix + dir + delimiter; slices.Contains(keys, k) {
					continue
				}
			}
			keys = append(keys, k)
		}
	}
	pageSize := f.listPageSize
	f.mu.Unlock()
	sortStrings(keys)
	start := 0
	if token != "" {
		start, _ = strconv.Atoi(token)
	}
	end := len(keys)
	truncated := false
	next := ""
	if pageSize > 0 && start+pageSize < len(keys) {
		end = start + pageSize
		truncated = true
		next = strconv.Itoa(end)
	}
	if start > len(keys) {
		start = len(keys)
	}
	type content struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type common struct {
		Prefix string `xml:"Prefix"`
	}
	var out struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		Name                  string    `xml:"Name"`
		Prefix                string    `xml:"Prefix"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
		Contents              []content `xml:"Contents"`
		CommonPrefixes        []common  `xml:"CommonPrefixes"`
	}
	out.Name, out.Prefix, out.IsTruncated, out.NextContinuationToken = f.bucket, prefix, truncated, next
	for _, k := range keys[start:end] {
		if delimiter != "" && strings.HasSuffix(k, delimiter) {
			out.CommonPrefixes = append(out.CommonPrefixes, common{k})
			continue
		}
		f.mu.Lock()
		obj := f.objects[k]
		f.mu.Unlock()
		out.Contents = append(out.Contents, content{Key: k, Size: int64(len(obj.data)), LastModified: obj.mod.Format(time.RFC3339)})
	}
	w.Header().Set("Content-Type", "application/xml")
	xml.NewEncoder(w).Encode(out)
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func testS3Config(f *fakeS3, cacheDir string) S3Config {
	return S3Config{
		Endpoint: f.endpoint, Bucket: f.bucket, Prefix: "snap", Region: f.region,
		AccessKey: f.access, SecretKey: f.secret, CacheDir: cacheDir, PartSize: 16, PathStyle: true,
	}
}

func TestS3PutGetStatListDeleteAndMultipart(t *testing.T) {
	f := newFakeS3(t)
	s := NewS3(testS3Config(f, t.TempDir()))
	ctx := context.Background()

	// Small body: single PUT.
	n, err := s.Put(ctx, "small.txt", strings.NewReader("hello"))
	if err != nil || n != 5 {
		t.Fatalf("small put: n=%d err=%v", n, err)
	}
	f.mu.Lock()
	completed := f.completed
	f.mu.Unlock()
	if completed != 0 {
		t.Fatalf("small put used multipart")
	}
	info, err := s.Stat(ctx, "small.txt")
	if err != nil || info.Key != "small.txt" || info.Size != 5 || info.ModTime.IsZero() {
		t.Fatalf("stat: %+v %v", info, err)
	}

	// Large body: multipart with PartSize chunks.
	big := bytes.Repeat([]byte("0123456789"), 5) // 50 bytes: 16+16+16+2
	n, err = s.Put(ctx, "dir/big.bin", bytes.NewReader(big))
	if err != nil || n != 50 {
		t.Fatalf("big put: n=%d err=%v", n, err)
	}
	f.mu.Lock()
	if f.completed != 1 || f.partCount["snap/dir/big.bin"] != 4 {
		t.Fatalf("multipart completed=%d parts=%d", f.completed, f.partCount["snap/dir/big.bin"])
	}
	f.mu.Unlock()
	rc, err := s.Get(ctx, "dir/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, big) {
		t.Fatalf("big content: %d bytes", len(got))
	}

	// List with pagination and prefix stripping.
	for _, k := range []string{"a/1", "a/2", "a/3"} {
		if _, err := s.Put(ctx, k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.listPageSize = 2
	f.mu.Unlock()
	list, err := s.List(ctx, "")
	if err != nil || len(list) != 5 {
		t.Fatalf("list: %+v err=%v", list, err)
	}
	keys := make([]string, len(list))
	for i, in := range list {
		keys[i] = in.Key
	}
	wantKeys := []string{"a/1", "a/2", "a/3", "dir/big.bin", "small.txt"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("list keys = %v, want %v", keys, wantKeys)
	}
	sub, err := s.List(ctx, "a/")
	if err != nil || len(sub) != 3 {
		t.Fatalf("list a/: %+v %v", sub, err)
	}

	// Missing keys.
	if _, err := s.Stat(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stat missing: %v", err)
	}
	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}

	// Delete.
	if err := s.Delete(ctx, "dir/big.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, "dir/big.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stat after delete: %v", err)
	}

	// A failed multipart upload aborts the upload.
	s.retryWait = time.Millisecond
	f.mu.Lock()
	f.failPart = 2
	f.mu.Unlock()
	if _, err := s.Put(ctx, "broken.bin", bytes.NewReader(bytes.Repeat([]byte("z"), 40))); err == nil {
		t.Fatal("put with failing part succeeded")
	}
	f.mu.Lock()
	aborted, uploads := f.aborted, len(f.uploads)
	f.mu.Unlock()
	if aborted != 1 || uploads != 0 {
		t.Fatalf("multipart not aborted: aborted=%d uploads=%d", aborted, uploads)
	}
}

func TestS3RejectsBadSignature(t *testing.T) {
	f := newFakeS3(t)
	cfg := testS3Config(f, t.TempDir())
	cfg.SecretKey = "wrong-secret"
	s := NewS3(cfg)
	if _, err := s.Put(context.Background(), "x", strings.NewReader("hi")); err == nil {
		t.Fatal("put with bad signature succeeded")
	}
	f.mu.Lock()
	bad := f.badSignatures
	f.mu.Unlock()
	if bad == 0 {
		t.Fatal("fake server did not see the bad signature")
	}
}

func TestS3LocalPathCache(t *testing.T) {
	f := newFakeS3(t)
	cacheDir := t.TempDir()
	cfg := testS3Config(f, cacheDir)
	cfg.PartSize = 64
	cfg.CacheMaxBytes = 25
	s := NewS3(cfg)
	ctx := context.Background()

	for k, v := range map[string]string{"k1": "1111111111", "k2": "2222222222", "k3": "3333333333", "k4": "4444444444"} {
		if _, err := s.Put(ctx, k, strings.NewReader(v)); err != nil {
			t.Fatal(err)
		}
	}
	getCount := func(key string) int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.gets["snap/"+key]
	}

	// Miss then hit: a cached file is not downloaded again.
	p, err := s.LocalPath("k1")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "1111111111" {
		t.Fatalf("cache content %q", b)
	}
	if getCount("k1") != 1 {
		t.Fatalf("k1 downloads = %d, want 1", getCount("k1"))
	}
	if p2, err := s.LocalPath("k1"); err != nil || p2 != p {
		t.Fatalf("cache hit: %q %v", p2, err)
	}
	if getCount("k1") != 1 {
		t.Fatalf("cache hit downloaded again: %d", getCount("k1"))
	}

	// Size changed remotely: re-download.
	if _, err := s.Put(ctx, "k1", strings.NewReader("aaaaaaaaaaaa")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LocalPath("k1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "aaaaaaaaaaaa" || getCount("k1") != 2 {
		t.Fatalf("size change: content=%q downloads=%d", b, getCount("k1"))
	}

	// Concurrent downloads of the same key are deduplicated.
	f.mu.Lock()
	f.getDelay = 30 * time.Millisecond
	f.mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	paths := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := s.LocalPath("k4")
			if err != nil {
				errs <- err
				return
			}
			paths <- p
		}()
	}
	wg.Wait()
	close(errs)
	close(paths)
	for err := range errs {
		t.Fatalf("concurrent LocalPath: %v", err)
	}
	if getCount("k4") != 1 {
		t.Fatalf("concurrent downloads = %d, want 1", getCount("k4"))
	}
	for p := range paths {
		if b, _ := os.ReadFile(p); string(b) != "4444444444" {
			t.Fatalf("concurrent content %q", b)
		}
	}
	f.mu.Lock()
	f.getDelay = 0
	f.mu.Unlock()

	// LRU eviction: k1 was used after k2, so k2 is evicted for k3.
	dir2 := t.TempDir()
	cfg2 := testS3Config(f, dir2)
	cfg2.PartSize = 64
	cfg2.CacheMaxBytes = 25
	s2 := NewS3(cfg2)
	if _, err := s2.LocalPath("k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.LocalPath("k2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.LocalPath("k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.LocalPath("k3"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key  string
		want bool
	}{{"k1", true}, {"k2", false}, {"k3", true}} {
		_, err := os.Stat(filepath.Join(dir2, tc.key))
		if (err == nil) != tc.want {
			t.Errorf("after LRU eviction %s exists=%v want %v", tc.key, err == nil, tc.want)
		}
	}

	// The file being returned is never evicted, even if it alone exceeds
	// the budget.
	dir3 := t.TempDir()
	cfg3 := testS3Config(f, dir3)
	cfg3.PartSize = 64
	cfg3.CacheMaxBytes = 3
	s3 := NewS3(cfg3)
	p3, err := s3.LocalPath("k2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p3); err != nil {
		t.Fatalf("returned file evicted: %v", err)
	}

	if _, err := s.LocalPath("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("localpath missing: %v", err)
	}
}

// Hibernating a sandbox again rewrites the same key with a blob of the same
// size (its memory): the node must not restore the previous one.
func TestS3LocalPathNeverReturnsAReplacedObject(t *testing.T) {
	f := newFakeS3(t)
	ctx := context.Background()
	node := NewS3(testS3Config(f, t.TempDir()))
	other := NewS3(testS3Config(f, t.TempDir()))
	for i, writer := range []*S3{node, node, other} {
		want := fmt.Sprintf("memory-%d", i)
		if _, err := writer.Put(ctx, "sb/mem", strings.NewReader(want)); err != nil {
			t.Fatal(err)
		}
		p, err := node.LocalPath("sb/mem")
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Fatalf("local copy = %q, want %q", b, want)
		}
	}
}

// The memory of a destroyed sandbox does not stay on the node's disk.
func TestS3DeleteRemovesTheLocalCopy(t *testing.T) {
	f := newFakeS3(t)
	ctx := context.Background()
	s := NewS3(testS3Config(f, t.TempDir()))
	if _, err := s.Put(ctx, "sb/mem", strings.NewReader("private memory")); err != nil {
		t.Fatal(err)
	}
	p, err := s.LocalPath("sb/mem")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "sb/mem"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("local copy after delete: %v", err)
	}
}

// The stores hold the memory and disks of sandboxes.
func TestStoreDirectoriesArePrivate(t *testing.T) {
	f := newFakeS3(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "cache")
	s := NewS3(testS3Config(f, dir))
	d, err := NewDisk(filepath.Join(t.TempDir(), "disk"))
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []SnapshotStore{s, d} {
		if _, err := st.Put(ctx, "sb/mem", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.LocalPath("sb/mem")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{dir, filepath.Dir(p), d.Dir, filepath.Join(d.Dir, "sb")} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %o, want 700", dir, fi.Mode().Perm())
		}
	}
}

// A busy bucket (503 SlowDown) does not fail a multi-gigabyte upload.
func TestS3RetriesABusyBucket(t *testing.T) {
	f := newFakeS3(t)
	ctx := context.Background()
	s := NewS3(testS3Config(f, t.TempDir()))
	s.retryWait = time.Millisecond
	big := bytes.Repeat([]byte("0123456789"), 5)
	setBusy := func() { f.mu.Lock(); f.busy = 2; f.mu.Unlock() }
	setBusy()
	if _, err := s.Put(ctx, "k", bytes.NewReader(big)); err != nil {
		t.Fatalf("put: %v", err)
	}
	setBusy()
	rc, err := s.Get(ctx, "k")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer rc.Close()
	if b, _ := io.ReadAll(rc); !bytes.Equal(b, big) {
		t.Fatalf("content = %q", b)
	}
}

// A 200 answer to a complete is a success only when it says so.
func TestS3CompleteErrorInsideA200(t *testing.T) {
	for _, answer := range []string{
		`<Error><Code>InternalError</Code><Message>try again</Message></Error>`,
		`<Error><Message>no code</Message></Error>`,
		`<?xml version="1.0"?> <Error><Code>Intern`,
		`<CompleteMultipartUploadRes`,
	} {
		f := newFakeS3(t)
		f.completeAnswer = answer
		s := NewS3(testS3Config(f, t.TempDir()))
		if _, err := s.Put(context.Background(), "k", bytes.NewReader(make([]byte, 40))); err == nil {
			t.Errorf("answer %q: put succeeded, nothing was stored", answer)
		}
	}
}

// An endpoint that accepts and never answers must not block the node, which
// hibernates its idle sandboxes one after the other.
func TestS3StalledEndpoint(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "start")
			w.(http.Flusher).Flush()
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)
	s := NewS3(S3Config{Endpoint: srv.URL, Bucket: "b"})
	s.stall = 50 * time.Millisecond

	done := make(chan error, 2)
	go func() {
		_, err := s.Put(context.Background(), "k", strings.NewReader("x"))
		done <- err
	}()
	go func() {
		rc, err := s.Get(context.Background(), "k")
		if err == nil {
			_, err = io.ReadAll(rc)
			rc.Close()
		}
		done <- err
	}()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, errStalled) {
				t.Errorf("err = %v, want errStalled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting for a stalled endpoint")
		}
	}
}

func TestDiskDeleteLeavesNoDirectories(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Deleting the last blob of one sandbox while others store theirs.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 50; n++ {
				key := fmt.Sprintf("sandboxes/%d-%d/hibernate/mem", i, n)
				if _, err := d.Put(ctx, key, strings.NewReader("x")); err != nil {
					t.Errorf("put: %v", err)
				}
				if _, err := d.List(ctx, "sandboxes/"); err != nil {
					t.Errorf("list: %v", err)
				}
				if err := d.Delete(ctx, key); err != nil {
					t.Errorf("delete: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	left, err := os.ReadDir(d.Dir)
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
}

// TestS3DoesNotFollowRedirects: a 307 answer would send a sandbox's memory
// again, to whatever host the answer names.
func TestS3DoesNotFollowRedirects(t *testing.T) {
	elsewhere := make(chan string, 10)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		elsewhere <- r.Method + " " + string(b)
	}))
	defer other.Close()
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer bucket.Close()
	s := NewS3(S3Config{Endpoint: bucket.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"})
	if _, err := s.Put(t.Context(), "sandboxes/x/mem", strings.NewReader("memory")); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("Put = %v, want the 307 as an error", err)
	}
	if rc, err := s.Get(t.Context(), "sandboxes/x/mem"); err == nil {
		rc.Close()
		t.Error("Get followed the redirect")
	}
	select {
	case got := <-elsewhere:
		t.Fatalf("sent to another host: %q", got)
	default:
	}
}

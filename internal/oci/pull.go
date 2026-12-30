package oci

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxDocument = 8 << 20 // of a manifest or a config
	maxLayers   = 256
	parallel    = 3 // layers downloaded at once
	tries       = 3
	enough      = 1 << 20 // what a try has to bring not to count as one of them
)

// stallAfter is how long a registry may send nothing before its connection
// counts as broken.
var stallAfter = time.Minute

var errStalled = errors.New("it stopped sending")

// Error is a failure whose text says what is wrong with the image or its
// registry, and nothing about this machine.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, args ...any) error { return &Error{fmt.Sprintf(format, args...)} }

// Limits are how much of an image is taken.
type Limits struct {
	Bytes int64 // of the files, and of the compressed layers
	Files int64
}

// Image is what the configuration of an image says.
type Image struct {
	Digest       string // of the manifest that was used
	Architecture string
	Env          []string
	Bytes        int64 // of the files that were unpacked
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	} `json:"platform"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []descriptor `json:"manifests"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

const accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// Puller downloads images.
type Puller struct {
	// Client makes the connections: who may be reached is up to its transport.
	Client *http.Client
	Arch   string // as in GOARCH
	Limits Limits
	// Room, when it is set, is asked before a layer is downloaded or unpacked
	// and now and then in between; its error ends the pull.
	Room func() error
	// Take, when it is set, waits until size more bytes may come to the disk; its
	// error ends the pull. Came is told how many of them did, or won't any more;
	// less than 0 when they have to come again.
	Take func(ctx context.Context, size int64) (came func(int64), err error)
	// Turn, when it is set, waits for a turn to write the files of a layer. No
	// download holds it, however slow its registry is.
	Turn func(ctx context.Context) (done func(), err error)
}

// NewClient returns a client for a Puller whose connections are made by dial. It
// follows a registry elsewhere, but never to plain http.
func NewClient(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: dial, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 15 * time.Second,
			ResponseHeaderTimeout: time.Minute, MaxIdleConnsPerHost: parallel, IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errorf("the registry redirects too often")
			}
			if req.URL.Scheme != "https" && !isLoopback(via[0].URL.Host) {
				return errorf("the registry redirects to an address without TLS")
			}
			return nil
		},
	}
}

type session struct {
	*Puller
	ref   Ref
	token string
}

// Pull unpacks the files of an image in the empty directory dir. Work is a
// directory for the layers as they come, which is left empty.
func (p *Puller) Pull(ctx context.Context, ref Ref, dir, work string) (*Image, error) {
	s := &session{Puller: p, ref: ref}
	want := ref.Digest
	name := ref.Tag
	if name == "" {
		name = want
	}
	m, got, err := s.manifest(ctx, name, want)
	if err != nil {
		return nil, err
	}
	if len(m.Manifests) > 0 {
		d, err := s.choose(m.Manifests)
		if err != nil {
			return nil, err
		}
		if m, got, err = s.manifest(ctx, d.Digest, d.Digest); err != nil {
			return nil, err
		}
	}
	if m.SchemaVersion != 2 || !digest.MatchString(m.Config.Digest) || len(m.Layers) == 0 {
		return nil, errorf("%s has no image that this server can read", ref)
	}
	if len(m.Layers) > maxLayers {
		return nil, errorf("%s has %d layers, over the %d allowed", ref, len(m.Layers), maxLayers)
	}
	var total int64
	for _, l := range m.Layers {
		if !digest.MatchString(l.Digest) || l.Size < 0 {
			return nil, errorf("%s has a broken manifest", ref)
		}
		if strings.Contains(l.MediaType, "foreign") || strings.Contains(l.MediaType, "nondistributable") || strings.HasSuffix(l.MediaType, "+encrypted") {
			return nil, errorf("%s has a layer that its registry does not give out", ref)
		}
		if total += l.Size; total > p.Limits.Bytes || total < 0 {
			return nil, errorf("%s is over the limit of %d MiB", ref, p.Limits.Bytes>>20)
		}
	}
	img, err := s.config(ctx, m.Config)
	if err != nil {
		return nil, err
	}
	img.Digest = got
	img.Bytes, err = s.layers(ctx, m.Layers, dir, work)
	return img, err
}

func (s *session) choose(l []descriptor) (descriptor, error) {
	var have []string
	for _, d := range l {
		if d.Platform == nil || d.Platform.OS != "linux" {
			continue
		}
		have = append(have, d.Platform.Architecture)
		// arm64 comes as v8 or without a variant; amd64/v3 needs a newer CPU.
		if d.Platform.Architecture == s.Arch && (d.Platform.Variant == "" || d.Platform.Variant == "v8") && digest.MatchString(d.Digest) {
			return d, nil
		}
	}
	return descriptor{}, errorf("%s has nothing for linux/%s (it has: %s)", s.ref, s.Arch, strings.Join(have, ", "))
}

// manifest reads a manifest or an index. want is its digest, when it is known.
func (s *session) manifest(ctx context.Context, name, want string) (*manifest, string, error) {
	b, err := s.document(ctx, "manifests/"+name, accept, want)
	if err != nil {
		return nil, "", err
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, "", errorf("%s has a broken manifest", s.ref)
	}
	sum := sha256.Sum256(b)
	return &m, "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (s *session) config(ctx context.Context, d descriptor) (*Image, error) {
	b, err := s.document(ctx, "blobs/"+d.Digest, "", d.Digest)
	if err != nil {
		return nil, err
	}
	var c struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Config       struct {
			Env []string `json:"Env"`
		} `json:"config"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, errorf("%s has a broken configuration", s.ref)
	}
	if c.OS != "" && c.OS != "linux" || c.Architecture != "" && c.Architecture != s.Arch {
		return nil, errorf("%s is for %s/%s, and this server runs linux/%s", s.ref, c.OS, c.Architecture, s.Arch)
	}
	return &Image{Architecture: c.Architecture, Env: c.Config.Env}, nil
}

func (s *session) document(ctx context.Context, path, accept, want string) ([]byte, error) {
	var b []byte
	err := s.retry(ctx, func() error {
		res, err := s.get(ctx, path, accept, 0)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		b, err = io.ReadAll(io.LimitReader(res.Body, maxDocument+1))
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(b) > maxDocument {
		return nil, errorf("%s: a manifest is too big", s.ref)
	}
	if sum := sha256.Sum256(b); want != "" && want != "sha256:"+hex.EncodeToString(sum[:]) {
		return nil, errorf("%s: the registry answered with something else than %s", s.ref, want)
	}
	return b, nil
}

// retry tries again what failed on the way, not what the registry refused.
func (s *session) retry(ctx context.Context, f func() error) error {
	return s.retryOn(ctx, func() (bool, error) { return false, f() })
}

// retryOn is retry for what goes on where the last try ended: one that got
// further is not counted.
func (s *session) retryOn(ctx context.Context, f func() (further bool, err error)) error {
	for try := 1; ; try++ {
		further, err := f()
		if further {
			try = 1
		}
		var final *Error
		var full *roomError
		if errors.As(err, &full) {
			return full.error
		}
		if err == nil || errors.As(err, &final) || ctx.Err() != nil {
			return err
		}
		if try == tries {
			return s.unreachable(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try) * 300 * time.Millisecond):
		}
	}
}

// unreachable says why a registry was not reached: whose name or address it is,
// but not from where.
func (s *session) unreachable(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return errorf("%s: could not reach the registry: %v", s.ref, err)
}

// do is Client.Do with a body whose reads fail when nothing comes for a while.
func (s *session) do(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	res, err := s.Client.Do(req.WithContext(ctx))
	if err != nil {
		cancel(nil)
		return nil, err
	}
	t := time.AfterFunc(stallAfter, func() { cancel(errStalled) })
	t.Stop()
	res.Body = &patient{ReadCloser: res.Body, ctx: ctx, cancel: cancel, t: t}
	return res, nil
}

type patient struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	t      *time.Timer // runs while a read waits
}

func (p *patient) Read(b []byte) (int, error) {
	p.t.Reset(stallAfter)
	n, err := p.ReadCloser.Read(b)
	p.t.Stop()
	if err != nil && context.Cause(p.ctx) == errStalled {
		err = errStalled
	}
	return n, err
}

func (p *patient) Close() error {
	p.t.Stop()
	err := p.ReadCloser.Close()
	p.cancel(nil)
	return err
}

// get asks the registry, with a token when it wants one. From is where the
// answer should begin: it is a 206 then, or a 200 with all of it.
func (s *session) get(ctx context.Context, path, accept string, from int64) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.ref.base()+s.ref.Repo+"/"+path, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if from > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
		}
		if s.token != "" {
			req.Header.Set("Authorization", "Bearer "+s.token)
		}
		res, err := s.do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusOK || from > 0 && res.StatusCode == http.StatusPartialContent {
			return res, nil
		}
		challenge := res.Header.Get("WWW-Authenticate")
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		switch code := res.StatusCode; {
		case code == http.StatusUnauthorized && attempt == 0:
			if err := s.authorize(ctx, challenge); err != nil {
				return nil, err
			}
		case code == http.StatusNotFound, code == http.StatusUnauthorized, code == http.StatusForbidden:
			return nil, errorf("%s is not there, or it is not public: only public images can be imported", s.ref)
		case code == http.StatusTooManyRequests:
			return nil, errorf("%s: the registry has a limit on downloads, which was reached: try again later", s.ref)
		case code >= 500:
			return nil, fmt.Errorf("the registry answered %d", code)
		default:
			return nil, errorf("%s: the registry answered %d", s.ref, code)
		}
	}
}

var challengeField = regexp.MustCompile(`([a-zA-Z]+)="([^"]*)"`)

// authorize gets a token for anybody, from where the registry says.
func (s *session) authorize(ctx context.Context, challenge string) error {
	scheme, rest, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return errorf("%s is not there, or it is not public: only public images can be imported", s.ref)
	}
	fields := map[string]string{}
	for _, m := range challengeField.FindAllStringSubmatch(rest, -1) {
		fields[strings.ToLower(m[1])] = m[2]
	}
	u, err := url.Parse(fields["realm"])
	if err != nil || u.Host == "" || u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Host) && isLoopback(s.ref.Host)) {
		return errorf("%s: the registry asks for a login this server does not know", s.ref)
	}
	q := u.Query()
	if fields["service"] != "" {
		q.Set("service", fields["service"])
	}
	q.Set("scope", "repository:"+s.ref.Repo+":pull")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	res, err := s.do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if res.StatusCode >= 500 {
		return fmt.Errorf("the login of the registry answered %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&t); err != nil || res.StatusCode != http.StatusOK || t.Token+t.AccessToken == "" {
		return errorf("%s is not there, or it is not public: only public images can be imported", s.ref)
	}
	if s.token = t.Token; s.token == "" {
		s.token = t.AccessToken
	}
	return nil
}

type fetched struct {
	path string
	err  error
}

// layers downloads a few layers at a time and unpacks them in their order. It
// returns the size of their files.
func (s *session) layers(ctx context.Context, l []descriptor, dir, work string) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	results := make([]chan fetched, len(l))
	for i := range l {
		results[i] = make(chan fetched, 1)
	}
	next, done := make(chan int), make(chan struct{})
	go func() {
		defer close(next)
		for i := range l {
			select {
			case next <- i:
			case <-ctx.Done():
				return
			}
		}
	}()
	workers := min(parallel, len(l))
	for range workers {
		go func() {
			defer func() { done <- struct{}{} }()
			// A token is for one request at a time; each has its own.
			mine := *s
			for i := range next {
				p := filepath.Join(work, fmt.Sprintf("layer-%d", i))
				results[i] <- fetched{p, mine.download(ctx, l[i], p)}
			}
		}()
	}
	defer func() {
		cancel()
		for range workers {
			<-done
		}
		for i := range l {
			os.Remove(filepath.Join(work, fmt.Sprintf("layer-%d", i)))
		}
	}()
	t, err := NewTree(dir)
	if err != nil {
		return 0, err
	}
	defer t.Close()
	left := s.Limits
	for i := range l {
		var f fetched
		select {
		case f = <-results[i]:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		if f.err != nil {
			return 0, f.err
		}
		if err := s.unpackInTurn(ctx, t, f.path, &left); err != nil {
			return 0, err
		}
		if err := os.Remove(f.path); err != nil {
			return 0, err
		}
	}
	return s.Limits.Bytes - left.Bytes, nil
}

func (s *session) unpackInTurn(ctx context.Context, t *Tree, layer string, left *Limits) error {
	if s.Turn != nil {
		done, err := s.Turn(ctx)
		if err != nil {
			return err
		}
		defer done()
	}
	return s.unpack(ctx, t, layer, left)
}

func (s *session) room() error {
	if s.Room == nil {
		return nil
	}
	if err := s.Room(); err != nil {
		return &roomError{err}
	}
	return nil
}

// roomError is an error of Room: of this machine, not of the way to the registry.
type roomError struct{ error }

func (e *roomError) Unwrap() error { return e.error }

// download puts a layer in the file path, once it is what its digest says. A
// connection that breaks costs only what it did not bring: the next one goes on
// from there.
func (s *session) download(ctx context.Context, d descriptor, path string) error {
	came := func(int64) {}
	if s.Take != nil {
		var err error
		if came, err = s.Take(ctx, d.Size); err != nil {
			return err
		}
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		came(d.Size)
		return err
	}
	p := &part{d: d, f: out, h: sha256.New(), came: came}
	defer func() { came(p.left()) }() // won't come any more
	return errors.Join(s.retryOn(ctx, func() (bool, error) { return s.more(ctx, p) }), out.Close())
}

// part is a layer as far as it was downloaded.
type part struct {
	d     descriptor
	f     *os.File
	h     hash.Hash // of the first have bytes
	have  int64
	most  int64 // that have ever was
	whole bool  // its registry gets ranges wrong: ask for all of it
	came  func(int64)
}

func (p *part) Write(b []byte) (int, error) {
	if n, err := p.f.WriteAt(b, p.have); err != nil {
		return n, err
	}
	p.h.Write(b)
	was := p.left()
	p.have += int64(len(b))
	p.most = max(p.most, p.have)
	p.came(was - p.left())
	return len(b), nil
}

func (p *part) left() int64 { return max(p.d.Size-p.have, 0) }

func (p *part) restart() error {
	was := p.left()
	p.h, p.have = sha256.New(), 0
	p.came(was - p.left())
	return p.f.Truncate(0)
}

func (p *part) done() bool {
	return p.have == p.d.Size && p.d.Digest == "sha256:"+hex.EncodeToString(p.h.Sum(nil))
}

// more is one try to download the rest of p. It got further when it brought
// enough that no try before it had.
func (s *session) more(ctx context.Context, p *part) (further bool, err error) {
	if err := s.room(); err != nil {
		return false, err
	}
	if p.whole && p.have > 0 {
		if err := p.restart(); err != nil {
			return false, err
		}
	}
	from := p.have
	// What went wrong with a range is tried once without one, as if the
	// connection had never brought anything.
	again := func(err error) (bool, error) {
		if from == 0 {
			return false, err
		}
		p.whole = true
		return true, cmp.Or(p.restart(), errRange)
	}
	res, err := s.get(ctx, "blobs/"+p.d.Digest, "", from)
	if err != nil {
		if final := (*Error)(nil); errors.As(err, &final) {
			return again(err)
		}
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPartialContent {
		if !startsAt(res.Header.Get("Content-Range"), from, p.d.Size) {
			return again(errRange)
		}
	} else if from > 0 {
		if err := p.restart(); err != nil {
			return false, err
		}
		from = 0
	}
	most := p.most
	_, err = io.Copy(p, io.LimitReader(&asking{r: res.Body, ask: s.room}, p.d.Size+1-p.have))
	further = p.have-most >= enough
	if full := (*roomError)(nil); errors.As(err, &full) {
		return false, err
	}
	switch {
	case p.done():
		return false, nil
	case p.have >= p.d.Size:
		return again(errorf("%s: a layer is not what its digest says", s.ref))
	case err == nil:
		err = io.ErrUnexpectedEOF
	}
	return further, err
}

var errRange = errors.New("it answered with another part of a layer")

// startsAt reports whether a Content-Range is of a file of this size, from
// there on.
func startsAt(header string, from, size int64) bool {
	rest, ok := strings.CutPrefix(header, fmt.Sprintf("bytes %d-", from))
	_, total, slash := strings.Cut(rest, "/")
	return ok && slash && (total == "*" || total == strconv.FormatInt(size, 10))
}

// asking asks again every so many bytes whether to go on.
type asking struct {
	r   io.Reader
	ask func() error
	n   int64
}

const askEvery = 64 << 20

func (a *asking) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if a.n += int64(n); a.n >= askEvery {
		a.n = 0
		if aerr := a.ask(); aerr != nil {
			return n, aerr
		}
	}
	return n, err
}

var (
	gzipMagic = []byte{0x1f, 0x8b}
	zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}
)

func isMagic(b, magic []byte) bool { return bytes.HasPrefix(b, magic) }

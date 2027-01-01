package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

const page = "https://app.example.com"

// fileNode is a node whose sandboxes answer every call for a file with what a
// hostile one would.
type fileNode struct {
	mu   sync.Mutex
	got  []*http.Request
	hold chan struct{} // if there is one, answers wait for it
}

func (n *fileNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/guest/v1/files") {
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: "sb1", State: proto.StateRunning, Runtime: "local"})
		return
	}
	n.mu.Lock()
	n.got = append(n.got, r.Clone(context.Background()))
	n.mu.Unlock()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Set-Cookie", "a=b")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Location", "https://evil.example.com")
	h.Set("Clear-Site-Data", `"*"`)
	if n.hold != nil {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-n.hold:
		case <-r.Context().Done():
		}
		return
	}
	io.WriteString(w, "the file")
}

func (n *fileNode) requests() []*http.Request {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.got)
}

func browserServer(t *testing.T, st store.Store, mod func(*Config)) (*testServer, *fileNode) {
	t.Helper()
	s := newTestServer(t, st, func(c *Config) {
		c.BrowserOrigins, c.OwnerCheck, c.PublicURL = []string{page}, 10*time.Millisecond, "https://eu.example.com/"
		if mod != nil {
			mod(c)
		}
	})
	n := &fileNode{}
	s.addNode(n)
	return s, n
}

func (s *testServer) browserToken(body string) proto.BrowserToken {
	s.t.Helper()
	return admIn[proto.BrowserToken](s, http.StatusCreated, "POST", "/admin/v1/owners/a/browser-tokens", body)
}

const readA = `{"sandbox_id":"sb1","person":"ann","action":"read_file","path":"/a b"}`

// fetch is what a page sends; origin "" is none.
func (s *testServer) fetch(method, path, origin, token string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequestWithContext(s.t.Context(), method, "https://eu.example.com"+path, strings.NewReader("body"))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Cookie", "c=d")
	req.Header.Set("Referer", page+"/w")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

const pathA = "/v1/sandboxes/sb1/files?path=%2Fa+b"

func TestParseBrowserOrigins(t *testing.T) {
	got, err := ParseBrowserOrigins(" https://App.example.com:443/, http://localhost:5173,https://b.example.com:8443,http://[::1]:80,https://app.example.com,")
	want := []string{"https://app.example.com", "http://localhost:5173", "https://b.example.com:8443", "http://[::1]"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := ParseBrowserOrigins(""); err != nil || len(got) != 0 {
		t.Fatalf("none: %q %v", got, err)
	}
	for _, bad := range []string{"*", "null", "app.example.com", "https://*.example.com", "http://app.example.com", "https://app.example.com/x",
		"https://app.example.com?x", "https://u@app.example.com", "ftp://localhost", "https://", "https://bücher.example", "https://a.example.com https://b.example.com"} {
		if got, err := ParseBrowserOrigins(bad); err == nil {
			t.Errorf("%q: %q", bad, got)
		}
	}
}

func TestBrowserTokenIsMade(t *testing.T) {
	st := store.NewMemory()
	s, _ := browserServer(t, st, func(c *Config) { c.Region = "eu" })
	s.addAdmin()
	s.addSandbox("sb1", "a")
	s.addSandbox("sb2", "b")
	before := time.Now()
	b := s.browserToken(readA)
	if !strings.HasPrefix(b.Token, "spb_eu_") || RegionOf(b.Token) != "eu" || !browserToken.MatchString(b.Token) || b.URL != "https://eu.example.com"+pathA {
		t.Fatalf("%+v", b)
	}
	if left := b.ExpiresAt.Sub(before); left <= 0 || left > browserTokenTTL {
		t.Fatalf("it is good for %v", left)
	}
	if b = s.browserToken(`{"sandbox_id":"sb1","person":"ann","action":"terminal"}`); b.URL != "wss://eu.example.com/v1/sandboxes/sb1/pty" {
		t.Fatalf("%+v", b)
	}
	const to = "/admin/v1/owners/a/browser-tokens"
	for _, body := range []string{
		`{}`,
		`{"sandbox_id":"sb1","action":"terminal"}`,
		`{"sandbox_id":"sb1","person":"..","action":"terminal"}`,
		`{"sandbox_id":"sb1","person":"a/b","action":"terminal"}`,
		`{"sandbox_id":"sb1","person":"ann","action":"exec"}`,
		`{"sandbox_id":"sb1","person":"ann","action":"terminal","path":"/a"}`,
		`{"sandbox_id":"sb1","person":"ann","action":"read_file"}`,
		`{"sandbox_id":"sb1","person":"ann","action":"terminal","ttl_sec":3600}`,
	} {
		s.admCode(http.StatusBadRequest, "invalid_request", "POST", to, body)
	}
	s.admCode(http.StatusBadRequest, "invalid_request", "DELETE", "/admin/v1/owners/a/people/%2E%2E/browser-tokens", "")
	s.admCode(http.StatusNotFound, "not_found", "POST", to, strings.Replace(readA, "sb1", "sb2", 1)) // another owner's

	has := func(s *testServer) bool {
		return slices.Contains(admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", "").Features, "browser_tokens")
	}
	off := newTestServer(t, st, nil)
	off.addAdmin()
	off.admCode(http.StatusNotImplemented, "not_supported", "POST", to, readA)
	if !has(s) || has(off) {
		t.Fatal("the features are wrong")
	}
	admIn[proto.Owner](s, 200, "PUT", "/admin/v1/owners/a/suspension", `{"reason":"unpaid"}`)
	s.admCode(http.StatusForbidden, "owner_suspended", "POST", to, readA)
}

func TestBrowserReadsAFile(t *testing.T) {
	log := &syncBuffer{}
	s, n := browserServer(t, store.NewMemory(), func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	s.addAdmin()
	s.addSandbox("sb1", "a")

	// The browser asks first.
	ask := func(path, origin, method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("OPTIONS", "https://eu.example.com"+path, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", method)
		req.Header.Set("Access-Control-Request-Headers", "authorization")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := ask(pathA, page, "GET")
	if h := rec.Header(); rec.Code != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != page || h.Get("Access-Control-Allow-Credentials") != "" ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), "Authorization") || !strings.Contains(h.Get("Access-Control-Allow-Methods"), "PUT") || h.Get("Vary") != "Origin" {
		t.Fatalf("%d %v", rec.Code, h)
	}
	// The page may continue its own trace here (docs/METRICS.md, "Traces").
	for _, name := range []string{"Traceparent", "Tracestate"} {
		if !slices.Contains(strings.Split(rec.Header().Get("Access-Control-Allow-Headers"), ", "), name) {
			t.Errorf("a page may not send %s: %q", name, rec.Header().Get("Access-Control-Allow-Headers"))
		}
	}
	for _, q := range [][3]string{{pathA, "https://evil.example.com", "GET"}, {pathA, page, "DELETE"}, {"/v1/sandboxes", page, "GET"}, {"/v1/sandboxes/sb1/exec", page, "POST"}} {
		if rec := ask(q[0], q[1], q[2]); rec.Code < 400 || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%v: %d %v", q, rec.Code, rec.Header())
		}
	}

	b := s.browserToken(readA)
	rec = s.fetch("GET", pathA, page, b.Token)
	if rec.Code != 200 || rec.Body.String() != "the file" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	if v := h.Values("Access-Control-Allow-Origin"); !slices.Equal(v, []string{page}) || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" || h.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("%v", h)
	}
	for _, name := range []string{"Set-Cookie", "Location", "Clear-Site-Data", "Access-Control-Allow-Credentials"} {
		if h.Get(name) != "" {
			t.Errorf("the sandbox sent the page %s", name)
		}
	}
	got := n.requests()
	if len(got) != 1 || got[0].URL.Query().Get("path") != "/a b" {
		t.Fatalf("%d requests: %v", len(got), got)
	}
	for _, name := range []string{"Authorization", "Cookie", "Origin", "Referer"} {
		if got[0].Header.Get(name) != "" {
			t.Errorf("%s reached the node", name)
		}
	}
	s.want(200, "a", "GET", pathA, "") // a key goes on as before
	if said := log.take(); strings.Contains(said, b.Token) || strings.Contains(said, strings.TrimPrefix(b.Token, "spb_")) {
		t.Fatalf("the log has the token: %s", said)
	}
}

// A token opens the one thing that it is for, once, and nothing after a mistake.
func TestBrowserTokenOpensOneThing(t *testing.T) {
	s, n := browserServer(t, store.NewMemory(), nil)
	s.addAdmin()
	s.addSandbox("sb1", "a")
	s.addSandbox("sb2", "a")
	s.addSandbox("sb3", "b")
	for name, q := range map[string][2]string{
		"another sandbox":           {"GET", strings.Replace(pathA, "sb1", "sb2", 1)},
		"another owner's sandbox":   {"GET", strings.Replace(pathA, "sb1", "sb3", 1)},
		"another file":              {"GET", "/v1/sandboxes/sb1/files?path=%2Fetc"},
		"another file after it":     {"GET", pathA + "&path=%2Fetc"},
		"no file":                   {"GET", "/v1/sandboxes/sb1/files"},
		"something more":            {"GET", pathA + "&mode=0777"},
		"writing it":                {"PUT", pathA},
		"deleting it":               {"DELETE", pathA},
		"a list":                    {"GET", "/v1/sandboxes/sb1/files/list?path=%2Fa+b"},
		"an archive":                {"POST", "/v1/sandboxes/sb1/files/archive"},
		"the sandbox":               {"GET", "/v1/sandboxes/sb1"},
		"a command":                 {"POST", "/v1/sandboxes/sb1/exec"},
		"a terminal as with a key":  {"GET", "/v1/sandboxes/sb1/pty"},
		"the other sandboxes, list": {"GET", "/v1/sandboxes"},
	} {
		b := s.browserToken(readA)
		if rec := s.fetch(q[0], q[1], page, b.Token); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := s.fetch("POST", "/mcp/sb1", page, s.browserToken(readA).Token); rec.Code != http.StatusForbidden { // whatever the token
		t.Errorf("MCP: %d %s", rec.Code, rec.Body)
	}
	if got := n.requests(); len(got) != 0 {
		t.Fatalf("%d requests reached the node", len(got))
	}

	b := s.browserToken(readA)
	if rec := s.fetch("GET", strings.Replace(pathA, "sb1", "sb2", 1), page, b.Token); rec.Code != http.StatusUnauthorized {
		t.Fatal(rec.Code)
	}
	if rec := s.fetch("GET", pathA, page, b.Token); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after a try at another sandbox: %d", rec.Code)
	}
	b = s.browserToken(strings.Replace(readA, "read", "write", 1))
	if rec := s.fetch("PUT", pathA, page, b.Token); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := s.fetch("PUT", pathA, page, b.Token); rec.Code != http.StatusUnauthorized || rec.Header().Get("Access-Control-Allow-Origin") != page {
		t.Fatalf("again: %d %v", rec.Code, rec.Header())
	}
	for _, bad := range []string{"spb_", "spb_" + strings.Repeat("0", 48), b.Token + "0"} {
		if rec := s.fetch("GET", pathA, page, bad); rec.Code != http.StatusUnauthorized {
			t.Errorf("%q: %d", bad, rec.Code)
		}
	}
}

func TestBrowserTokenIsUsedOnce(t *testing.T) {
	st := store.NewMemory()
	s, n := browserServer(t, st, nil)
	s.addAdmin()
	s.addSandbox("sb1", "a")
	other, m := browserServer(t, st, nil) // another gateway
	b := s.browserToken(readA)
	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = []*testServer{s, other}[i%2].fetch("GET", pathA, page, b.Token).Code
		}()
	}
	wg.Wait()
	slices.Sort(codes)
	if codes[0] != 200 || codes[1] != 401 || codes[19] != 401 || len(n.requests())+len(m.requests()) != 1 {
		t.Fatalf("%v, %d requests at the node", codes, len(n.requests())+len(m.requests()))
	}
}

func TestBrowserTokenNeedsItsOrigin(t *testing.T) {
	s, n := browserServer(t, store.NewMemory(), nil)
	s.addAdmin()
	s.addSandbox("sb1", "a")
	b := s.browserToken(readA)
	for _, origin := range []string{"", "null", "https://evil.example.com", "http://app.example.com", page + ".evil.example.com", page + ":8443", "https://eu.example.com"} {
		rec := s.fetch("GET", pathA, origin, b.Token)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("origin %q: %d %v", origin, rec.Code, rec.Header())
		}
	}
	two := httptest.NewRequest("GET", "https://eu.example.com"+pathA, nil)
	two.Header = http.Header{"Origin": {page, "https://evil.example.com"}, "Authorization": {"Bearer " + b.Token}}
	rec := httptest.NewRecorder()
	if s.Handler().ServeHTTP(rec, two); rec.Code != http.StatusForbidden {
		t.Errorf("two origins: %d", rec.Code)
	}
	if len(n.requests()) != 0 {
		t.Fatal("one reached the node")
	}
	// None of them could spend it.
	if rec := s.fetch("GET", pathA, page, b.Token); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestBrowserTokenEnds(t *testing.T) {
	st := store.NewMemory()
	s, _ := browserServer(t, st, func(c *Config) { c.Region = "eu" })
	adm := s.addAdmin()
	s.addSandbox("sb1", "a")
	refused := func(what, token string, code int) {
		t.Helper()
		if rec := s.fetch("GET", pathA, page, token); rec.Code != code {
			t.Errorf("%s: %d %s", what, rec.Code, rec.Body)
		}
	}
	old := NewToken(proto.BrowserTokenPrefix, "eu")
	if err := st.AddBrowserToken(t.Context(), store.BrowserToken{Hash: store.HashKey(old), OwnerID: "a", Person: "ann", SandboxID: "sb1",
		Action: proto.BrowserReadFile, Path: "/a b", AdminID: adm.ID, ExpiresAt: time.Now().Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	refused("expired", old, 401)

	rec := s.fetch("GET", pathA, page, NewToken(proto.BrowserTokenPrefix, "us"))
	if e := decode[apiErrorBody](t, rec.Body.String()); rec.Code != 401 || e.Code != proto.CodeWrongRegion {
		t.Errorf("another region: %d %s", rec.Code, rec.Body)
	}

	ann, bob := s.browserToken(readA).Token, s.browserToken(strings.Replace(readA, "ann", "bob", 1)).Token
	admIn[struct{}](s, http.StatusNoContent, "DELETE", "/admin/v1/owners/b/people/ann/browser-tokens", "") // out of another one
	admIn[struct{}](s, http.StatusNoContent, "DELETE", "/admin/v1/owners/a/people/bob/browser-tokens", "")
	refused("a person who is out", bob, 401)
	refused("one who isn't", ann, 200)

	asleep := s.browserToken(readA).Token
	admIn[proto.Owner](s, 200, "PUT", "/admin/v1/owners/a/suspension", `{"reason":"unpaid"}`)
	refused("suspended", asleep, 403)
	admIn[proto.Owner](s, 200, "DELETE", "/admin/v1/owners/a/suspension", "")

	revoked := s.browserToken(readA).Token
	if err := st.RevokeAdminToken(t.Context(), adm.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	refused("the admin token is revoked", revoked, 401)
}

// downloads is a file on its way; ended is closed when it is.
func (s *testServer) download(n *fileNode, token string) (ended chan struct{}) {
	s.t.Helper()
	ended, before := make(chan struct{}), len(n.requests())
	go func() {
		defer close(ended)
		defer func() { recover() }() // http.ErrAbortHandler: the answer is cut
		s.fetch("GET", pathA, page, token)
	}()
	for end := time.Now().Add(10 * time.Second); len(n.requests()) == before; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			s.t.Fatal("it doesn't start")
		}
	}
	return ended
}

func open(ch chan struct{}) bool {
	select {
	case <-ch:
		return false
	case <-time.After(100 * time.Millisecond): // ten looks at the store
		return true
	}
}

func TestWhatABrowserHasOpenEnds(t *testing.T) {
	st := &blindStore{Memory: store.NewMemory()}
	s, n := browserServer(t, st, nil)
	n.hold = make(chan struct{})
	defer close(n.hold)
	adm := s.addAdmin()
	s.addSandbox("sb1", "a")
	other := newTestServer(t, st, nil) // a gateway that knows nothing of what is open
	other.keys["admin"] = s.keys["admin"]

	ann, bob := s.download(n, s.browserToken(readA).Token), s.download(n, s.browserToken(strings.Replace(readA, "ann", "bob", 1)).Token)
	if !open(ann) || !open(bob) {
		t.Fatal("one ended by itself")
	}
	st.blind(true)
	if !open(ann) {
		t.Fatal("it ended because the store doesn't answer")
	}
	st.blind(false)
	admIn[struct{}](other, http.StatusNoContent, "DELETE", "/admin/v1/owners/a/people/ann/browser-tokens", "")
	select {
	case <-ann:
	case <-time.After(10 * time.Second):
		t.Fatal("it goes on after the person is out")
	}
	if !open(bob) {
		t.Fatal("that of another person ended too")
	}
	if err := st.RevokeAdminToken(t.Context(), adm.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bob:
	case <-time.After(10 * time.Second):
		t.Fatal("it goes on after the admin token was revoked")
	}
	if left := s.browsers.all(); len(left) != 0 {
		t.Fatalf("%d are still known", len(left))
	}
}

// blindStore can fail to say which tokens are there.
type blindStore struct {
	*store.Memory
	mu sync.Mutex
	no bool
}

func (b *blindStore) blind(no bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.no = no
}

func (b *blindStore) LiveBrowserTokens(ctx context.Context, hashes []string, now time.Time) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.no {
		return nil, errors.New("no answer")
	}
	return b.Memory.LiveBrowserTokens(ctx, hashes, now)
}

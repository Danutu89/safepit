package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

func TestTimeoutReaper(t *testing.T) {
	a, c := start(t, app.Config{ReaperInterval: 20 * time.Millisecond})
	ctx := context.Background()

	var sb proto.Sandbox
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{TimeoutSec: 3600}); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	if sb.ExpiresAt == nil {
		t.Fatal("expires_at not returned for timeout_sec")
	}
	if d := time.Until(*sb.ExpiresAt); d < 50*time.Minute || d > 70*time.Minute {
		t.Fatalf("expires_at = %v (in %v), want ~1h", sb.ExpiresAt, d)
	}

	// Make the sandbox expire now in the store; the reaper destroys it
	// through the normal delete path.
	past := time.Now().UTC().Add(-time.Second)
	if err := a.Store.SetSandboxExpiry(ctx, sb.ID, &past); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes/"+sb.ID, nil)
		req.Header.Set("Authorization", "Bearer "+c.key)
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expired sandbox still present (status %d)", resp.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := a.Node.Get(sb.ID); !errors.Is(err, runtime.ErrNotFound) {
		t.Fatalf("node still has expired sandbox: %v", err)
	}
	// The destroy is recorded right after the sandbox's record goes, which is
	// what the loop above waited for.
	for {
		usage, err := a.Store.ListUsage(ctx, sb.ID)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]bool{}
		for _, u := range usage {
			kinds[u.Kind] = true
		}
		if kinds["create"] && kinds["destroy"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage after reaper: %+v", usage)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPreviewTokens(t *testing.T) {
	_, c := start(t, app.Config{})
	ctx := context.Background()

	devServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "dev:%s", r.URL.RequestURI())
	}))
	defer devServer.Close()
	_, portStr, _ := net.SplitHostPort(devServer.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	previewHost := strconv.Itoa(port) + "-"

	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{PreviewAuth: "token"}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if sb.PreviewAuth != "token" {
		t.Fatalf("preview_auth = %q", sb.PreviewAuth)
	}
	previewHost += sb.ID + ".safepit.safepit-test.local"

	var got struct {
		URL string `json:"url"`
	}
	if code := c.do("GET", "/v1/sandboxes/"+sb.ID+"/preview/"+portStr, nil, &got); code != http.StatusOK {
		t.Fatalf("preview url: %d", code)
	}
	u, err := url.Parse(got.URL)
	if err != nil {
		t.Fatal(err)
	}
	token := u.Query().Get("safepit_token")
	if token == "" {
		t.Fatalf("token preview URL has no safepit_token: %q", got.URL)
	}
	if u.Hostname() != previewHost {
		t.Fatalf("preview URL host = %q, want hostname %q", u.Host, previewHost)
	}
	// MCP also returns the token URL.
	mcpURL := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "get_preview_url", "arguments": map[string]any{"port": port}}))
	if !strings.Contains(mcpURL, "safepit_token="+token) {
		t.Fatalf("mcp preview URL = %q, want token", mcpURL)
	}

	hc := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	do := func(path string, cookie *http.Cookie) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", c.base+path, nil)
		req.Host = previewHost
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// No token and no cookie: 401.
	resp := do("/secret?x=1", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	// Wrong token: 401.
	resp = do("/secret?x=1&safepit_token=wrong", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	// Valid token: sets an HttpOnly SameSite=Lax host cookie and redirects
	// to the URL without safepit_token.
	resp = do("/secret?x=1&safepit_token="+token, nil)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("valid token: %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if strings.Contains(loc, "safepit_token") || !strings.HasSuffix(loc, "/secret?x=1") {
		t.Fatalf("redirect location = %q", loc)
	}
	var cookie *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == "safepit_preview" {
			cookie = ck
		}
	}
	if cookie == nil || cookie.Value != token || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Secure {
		t.Fatalf("preview cookie = %+v", cookie)
	}
	if sc := resp.Header.Get("Set-Cookie"); !strings.Contains(sc, "HttpOnly") || !strings.Contains(sc, "SameSite=Lax") {
		t.Fatalf("Set-Cookie = %q", sc)
	}

	// The cookie authorizes subsequent requests on the preview host.
	resp = do(loc, cookie)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != "dev:/secret?x=1" {
		t.Fatalf("with cookie: %d %q", resp.StatusCode, b)
	}
	// A wrong cookie is refused.
	resp = do(loc, &http.Cookie{Name: "safepit_preview", Value: "nope"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad cookie: %d", resp.StatusCode)
	}

	// Public (default) previews need no token.
	var pub proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &pub); code != http.StatusCreated {
		t.Fatalf("create public: %d", code)
	}
	if pub.PreviewAuth != "public" {
		t.Fatalf("default preview_auth = %q", pub.PreviewAuth)
	}
	var pubURL struct {
		URL string `json:"url"`
	}
	c.do("GET", "/v1/sandboxes/"+pub.ID+"/preview/"+portStr, nil, &pubURL)
	if strings.Contains(pubURL.URL, "safepit_token") {
		t.Fatalf("public preview URL has token: %q", pubURL.URL)
	}
	req, _ := http.NewRequest("GET", c.base+"/public", nil)
	req.Host = strconv.Itoa(port) + "-" + pub.ID + ".safepit.safepit-test.local"
	presp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	pb, _ := io.ReadAll(presp.Body)
	presp.Body.Close()
	if presp.StatusCode != http.StatusOK || string(pb) != "dev:/public" {
		t.Fatalf("public preview: %d %q", presp.StatusCode, pb)
	}

	// Unknown preview_auth is a 400.
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{PreviewAuth: "bogus"}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad preview_auth: %d", code)
	}
	_ = ctx
}

func TestUnknownTemplateRejected(t *testing.T) {
	a, c := start(t, app.Config{})
	ctx := context.Background()
	before, err := a.Store.ListTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundBase := false
	for _, tpl := range before {
		if tpl.ID == "base" {
			foundBase = true
		}
	}
	if !foundBase {
		t.Fatalf("default template base not seeded: %+v", before)
	}
	code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Template: "made-up-template"})
	var pe proto.Error
	if err := json.Unmarshal(body, &pe); err != nil || pe.Error != `unknown template "made-up-template"` {
		t.Fatalf("unknown template: %d %s", code, body)
	}
	if code != http.StatusBadRequest {
		t.Fatalf("unknown template status: %d", code)
	}
	after, _ := a.Store.ListTemplates(ctx)
	if len(after) != len(before) {
		t.Fatalf("unknown template inserted a row: before=%+v after=%+v", before, after)
	}
	// The default template still creates sandboxes.
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create with base: %d %s", code, body)
	}
}

func TestRateLimit(t *testing.T) {
	const refill = time.Second
	a, c := start(t, app.Config{RateLimit: 1, RateBurst: 1})
	ctx := context.Background()

	do := func(key string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	sent := time.Now()
	resp, _ := do(c.key)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: %d", resp.StatusCode)
	}
	resp, b := do(c.key)
	// A machine so slow that the token was back by then shows nothing: again.
	for try := 0; resp.StatusCode == http.StatusOK && time.Since(sent) >= refill && try < 10; try++ {
		sent = time.Now()
		do(c.key)
		resp, b = do(c.key)
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second request: %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 missing Retry-After")
	}
	var pe proto.Error
	if err := json.Unmarshal(b, &pe); err != nil || !strings.Contains(pe.Error, "rate limit") {
		t.Fatalf("429 body: %q", b)
	}
	// Another API key has its own bucket.
	key2, err := a.Gateway.CreateAPIKey(ctx, "o2", "second")
	if err != nil {
		t.Fatal(err)
	}
	if resp, _ := do(key2); resp.StatusCode != http.StatusOK {
		t.Fatalf("other key: %d", resp.StatusCode)
	}
	// The first key recovers after a token refills (bounded wait).
	deadline := time.Now().Add(10 * refill)
	for {
		if resp, _ := do(c.key); resp.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rate limit did not recover")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOwnerQuota(t *testing.T) {
	a, c := start(t, app.Config{MaxSandboxesPerOwner: 1})
	ctx := context.Background()

	create := func(key string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest("POST", c.base+"/v1/sandboxes", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	code, body := create(c.key)
	if code != http.StatusCreated {
		t.Fatalf("create 1: %d %s", code, body)
	}
	var sb proto.Sandbox
	json.Unmarshal(body, &sb)

	code, body = create(c.key)
	if code != http.StatusTooManyRequests || !strings.Contains(string(body), "quota") {
		t.Fatalf("create over quota: %d %s", code, body)
	}
	// Another owner is unaffected.
	key2, err := a.Gateway.CreateAPIKey(ctx, "o2", "second")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := create(key2); code != http.StatusCreated {
		t.Fatalf("other owner create: %d %s", code, body)
	}
	// Deleting frees quota.
	if code := c.do("DELETE", "/v1/sandboxes/"+sb.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	code, body = create(c.key)
	if code != http.StatusCreated {
		t.Fatalf("create after delete: %d %s", code, body)
	}
	var sb2 proto.Sandbox
	json.Unmarshal(body, &sb2)
	// Fork is also subject to the quota.
	req, _ := http.NewRequest("POST", c.base+"/v1/sandboxes/"+sb2.ID+"/fork", nil)
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	fb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(fb), "quota") {
		t.Fatalf("fork over quota: %d %s", resp.StatusCode, fb)
	}
}

func TestOwnerQuotaConcurrent(t *testing.T) {
	a, c := start(t, app.Config{MaxSandboxesPerOwner: 2})
	ctx := context.Background()

	const n = 8
	startCh := make(chan struct{})
	results := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			req, _ := http.NewRequest("POST", c.base+"/v1/sandboxes", strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+c.key)
			req.Header.Set("Content-Type", "application/json")
			resp, err := c.hc.Do(req)
			if err != nil {
				results <- -1
				return
			}
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	close(startCh)
	wg.Wait()
	close(results)

	created, limited, other := 0, 0, 0
	for code := range results {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			limited++
		default:
			other++
		}
	}
	if created != 2 || limited != n-2 || other != 0 {
		t.Fatalf("concurrent creates with max=2: created=%d limited=%d other=%d", created, limited, other)
	}
	list, err := a.Store.ListSandboxes(ctx, "dev")
	if err != nil || len(list) != 2 {
		t.Fatalf("sandboxes after concurrent creates: %d %v", len(list), err)
	}
}

// startWSEcho starts a raw RFC 6455 WebSocket echo server on 127.0.0.1 and
// returns its port and the server value.
func startWSEcho(t *testing.T) (int, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "not a websocket request", http.StatusBadRequest)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		// Read one masked text frame from the client.
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(rw, hdr); err != nil {
			return
		}
		if hdr[0]&0x0f != 0x1 || hdr[1]&0x80 == 0 {
			return
		}
		n := int(hdr[1] & 0x7f)
		if n >= 126 {
			return // test frames are short
		}
		mask := make([]byte, 4)
		if _, err := io.ReadFull(rw, mask); err != nil {
			return
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(rw, payload); err != nil {
			return
		}
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
		// Echo one unmasked text frame back.
		frame := append([]byte{0x81, byte(n)}, payload...)
		conn.Write(frame)
	}))
	t.Cleanup(srv.Close)
	_, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return port, srv
}

func wsRoundTrip(t *testing.T, base, previewHost string) {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	keyBytes := make([]byte, 16)
	rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", previewHost, key)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("websocket handshake: %d %s", resp.StatusCode, b)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("upgrade header = %q", resp.Header.Get("Upgrade"))
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if got, want := resp.Header.Get("Sec-WebSocket-Accept"), base64.StdEncoding.EncodeToString(sum[:]); got != want {
		t.Fatalf("Sec-WebSocket-Accept = %q, want %q", got, want)
	}

	// Send a masked text frame "hello".
	payload := []byte("hello")
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	frame := []byte{0x81, 0x80 | byte(len(payload))}
	frame = append(frame, mask[:]...)
	for i, c := range payload {
		frame = append(frame, c^mask[i%4])
	}
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	// Read the echoed unmasked frame.
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil {
		t.Fatalf("read echo header: %v", err)
	}
	if head[0] != 0x81 || head[1] != byte(len(payload)) {
		t.Fatalf("echo frame header = %x", head)
	}
	echoed := make([]byte, len(payload))
	if _, err := io.ReadFull(br, echoed); err != nil {
		t.Fatalf("read echo payload: %v", err)
	}
	if string(echoed) != "hello" {
		t.Fatalf("echoed payload = %q", echoed)
	}
}

func TestWebSocketPreviewTunnel(t *testing.T) {
	port, _ := startWSEcho(t)
	_, c := start(t, app.Config{}) // app role all reaches the node through the outbound tunnel
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	host := fmt.Sprintf("%d-%s.safepit.safepit-test.local", port, sb.ID)
	wsRoundTrip(t, c.base, host)
}

func TestWebSocketPreviewDirect(t *testing.T) {
	port, _ := startWSEcho(t)
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{{"node1", 0, false}})
	var parent proto.Sandbox
	if code, body := env.api.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	} else if err := json.Unmarshal(body, &parent); err != nil {
		t.Fatal(err)
	}
	host := fmt.Sprintf("%d-%s.safepit.safepit-test.local", port, parent.ID)
	wsRoundTrip(t, env.api.base, host)
}

var _ = slog.Default

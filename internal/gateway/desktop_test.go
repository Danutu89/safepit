package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// deskNode is a node whose sandboxes have a desktop: a page, and a WebSocket
// that keeps what it is sent and says "screen" when it opens.
type deskNode struct {
	mu   sync.Mutex
	got  []byte
	seen []*http.Request
}

const deskPreview = "/preview/6080"

func (n *deskNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, path, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes/"), "/")
	if !ok && r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !strings.HasPrefix("/"+path, deskPreview) {
		http.NotFound(w, r)
		return
	}
	n.mu.Lock()
	n.seen = append(n.seen, r)
	n.mu.Unlock()
	if !ws.Requested(r) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		io.WriteString(w, "page "+r.Header.Get(proto.HeaderPreviewPath))
		return
	}
	if o, err := url.Parse(r.Header.Get("Origin")); err != nil || o.Host != r.Host { // as web.py
		http.Error(w, "not from this page", http.StatusForbidden)
		return
	}
	c, err := ws.Accept(w, r, 1<<20)
	if err != nil {
		return
	}
	defer c.Close(ws.CloseNormal, "")
	_ = c.Write([]byte("screen"))
	for {
		b, _, err := c.Read()
		if err != nil {
			return
		}
		n.mu.Lock()
		n.got = append(n.got, b...)
		n.mu.Unlock()
	}
}

// waitGot waits until the desktop was sent want, and nothing else.
func (n *deskNode) waitGot(t *testing.T, want string) {
	t.Helper()
	var got string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		n.mu.Lock()
		got = string(n.got)
		n.mu.Unlock()
		if len(got) >= len(want) {
			break
		}
	}
	if got != want {
		t.Fatalf("the desktop got %q, want %q", got, want)
	}
}

type deskServer struct {
	*testServer
	node *deskNode
	gw   *httptest.Server
}

func newDeskServer(t *testing.T, mod func(*Config)) *deskServer {
	s := &deskServer{testServer: newTestServer(t, store.NewMemory(), mod), node: &deskNode{}}
	s.addNode(s.node)
	s.addDesk("sbdesk", "token", nil)
	s.gw = httptest.NewServer(s.Handler())
	t.Cleanup(s.gw.Close)
	return s
}

func (s *deskServer) addDesk(id, auth string, expires *time.Time) {
	s.t.Helper()
	if err := s.cfg.Store.CreateSandbox(s.t.Context(), store.Sandbox{
		ID: id, OwnerID: "a", TemplateID: "desktop", NodeID: "n1", Runtime: "local", State: proto.StateRunning, PreviewAuth: auth, ExpiresAt: expires,
	}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *deskServer) link(body string) proto.DesktopStream {
	s.t.Helper()
	var out proto.DesktopStream
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, "a", "POST", "/v1/sandboxes/sbdesk/desktop/stream", body)), &out); err != nil {
		s.t.Fatal(err)
	}
	return out
}

// get asks for what a link names, as a browser would.
func (s *deskServer) get(link string, mod func(*http.Request)) *http.Response {
	s.t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		s.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodGet, s.gw.URL+u.RequestURI(), nil)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Host = u.Host
	if mod != nil {
		mod(req)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// hostTransport sends requests to the gateway under another host.
type hostTransport string

func (h hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = string(h)
	return http.DefaultTransport.RoundTrip(r)
}

// watch opens the WebSocket of a link.
func (s *deskServer) watch(link string) (*ws.Conn, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	c, err := ws.Dial(s.t.Context(), hostTransport(u.Host), s.gw.URL+u.EscapedPath()+"websockify", http.Header{"Origin": {"http://" + u.Host}}, 1<<20)
	if err == nil {
		s.t.Cleanup(func() { c.Close(ws.CloseNormal, "") })
		if b, _, err := c.Read(); string(b) != "screen" {
			s.t.Fatalf("the viewer got %q %v first", b, err)
		}
	}
	return c, err
}

func (s *deskServer) mustWatch(link string) *ws.Conn {
	s.t.Helper()
	c, err := s.watch(link)
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

// wantClosed waits for the end of a viewer's connection.
func wantClosed(t *testing.T, c *ws.Conn, why string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, _, err := c.Read(); done <- err }()
	select {
	case err := <-done:
		var bye *ws.CloseError
		if !errors.As(err, &bye) || bye.Code != ws.ClosePolicy || !strings.Contains(bye.Reason, why) {
			t.Fatalf("closed with %v, want %q", err, why)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the viewer is still connected")
	}
}

func (s *deskServer) wantRefused(link string) {
	s.t.Helper()
	if resp := s.get(link, nil); resp.StatusCode != http.StatusUnauthorized {
		s.t.Errorf("the page of the link: %d, want 401", resp.StatusCode)
	}
	var se *ws.StatusError
	if _, err := s.watch(link); !errors.As(err, &se) || se.Response.StatusCode != http.StatusUnauthorized {
		s.t.Errorf("the WebSocket of the link: %v, want 401", err)
	}
}

func TestDesktopStreamAnswer(t *testing.T) {
	s := newDeskServer(t, nil)
	soon := time.Now().Add(10 * time.Minute).UTC().Truncate(time.Second)
	s.addDesk("sbsoon", "token", &soon)
	s.addDesk("sbpublic", "public", nil)

	l := s.link("")
	if left := time.Until(l.ExpiresAt); !l.ViewOnly || left < 59*time.Minute || left > time.Hour {
		t.Errorf("a link by default: %+v", l)
	}
	if !strings.HasPrefix(l.URL, "https://6080-sbdesk.safepit.test.local/.safepit/stream/") || !strings.HasSuffix(l.URL, "/?view_only=1&resize=scale") ||
		strings.Contains(l.URL, s.keys["a"]) {
		t.Errorf("url %s", l.URL)
	}
	if l := s.link(`{"view_only":false,"ttl_sec":60}`); l.ViewOnly || time.Until(l.ExpiresAt) > time.Minute || !strings.HasSuffix(l.URL, "/") {
		t.Errorf("a link that controls: %+v", l)
	}
	var capped proto.DesktopStream
	if err := json.Unmarshal([]byte(s.want(201, "a", "POST", "/v1/sandboxes/sbsoon/desktop/stream", `{"ttl_sec":86400}`)), &capped); err != nil || !capped.ExpiresAt.Equal(soon) {
		t.Errorf("a link outlives its sandbox: %+v %v", capped, err)
	}
	for _, ttl := range []int{-1, 59, 86401} {
		s.want(400, "a", "POST", "/v1/sandboxes/sbdesk/desktop/stream", fmt.Sprintf(`{"ttl_sec":%d}`, ttl))
	}
	s.want(409, "a", "POST", "/v1/sandboxes/sbpublic/desktop/stream", "")
	for _, method := range []string{"POST", "DELETE"} {
		s.want(404, "b", method, "/v1/sandboxes/sbdesk/desktop/stream", "") // not theirs
	}
	// The token for the MCP endpoint of a sandbox makes no links to it.
	s.addKey("bound", nil, "sbdesk")
	s.want(403, "bound", "POST", "/v1/sandboxes/sbdesk/desktop/stream", "")
}

// The page can be framed by any site, works without cookies, and nobody but the
// browser gets to see the token.
func TestDesktopStreamPage(t *testing.T) {
	s := newDeskServer(t, nil)
	link := s.link("").URL
	token := strings.Split(link, "/")[5]
	resp := s.get(link, func(r *http.Request) {
		r.Header.Set("Referer", link)
		r.Header.Set("Cookie", previewCookieName+"=secret; other=1")
	})
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "page /" {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	if h := resp.Header; h.Get("Content-Security-Policy") != "frame-ancestors *" || h.Get("X-Frame-Options") != "" ||
		h.Get("Referrer-Policy") != "no-referrer" || h.Get("Set-Cookie") != "" {
		t.Errorf("headers %v", h)
	}
	if body, _ := io.ReadAll(s.get(strings.Split(link, "?")[0]+"app/ui%20x.js", nil).Body); string(body) != "page /app/ui%20x.js" {
		t.Errorf("a file of the page: %q", body)
	}
	var sent bytes.Buffer
	for _, r := range s.node.seen {
		r.Write(&sent)
	}
	if strings.Contains(sent.String(), token) || strings.Contains(sent.String(), "secret") || !strings.Contains(sent.String(), "other=1") {
		t.Errorf("the node got\n%s", &sent)
	}

	if resp := s.get(strings.TrimSuffix(strings.Split(link, "?")[0], "/")+"?x=1", nil); resp.StatusCode != 302 || resp.Header.Get("Location") != streamPath+token+"/?x=1" {
		t.Errorf("without the last slash: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	for name, mod := range map[string]func(*http.Request){
		"POST": func(r *http.Request) { r.Method = "POST" },
		"another WebSocket": func(r *http.Request) {
			r.URL.Path = strings.TrimSuffix(r.URL.Path, "/") + "/other"
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		},
	} {
		if resp := s.get(link, mod); resp.StatusCode != 405 && resp.StatusCode != 404 {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	// The preview itself still wants its own token, and stays out of frames.
	if resp := s.get("https://6080-sbdesk.safepit.test.local/", nil); resp.StatusCode != 401 {
		t.Errorf("the preview without a token: %d", resp.StatusCode)
	}
}

// An upgrade that doesn't look like a WebSocket must not get around the filter.
func TestDesktopStreamNoOtherUpgrade(t *testing.T) {
	s := newDeskServer(t, nil)
	link := strings.Split(s.link("").URL, "?")[0] + "websockify"
	for _, h := range []http.Header{
		{"Connection": {"keep-alive"}, "Upgrade": {"websocket"}},
		{"Connection": {"Upgrade"}, "Upgrade": {"rfb"}},
	} {
		s.node.seen = nil
		resp := s.get(link, func(r *http.Request) {
			for k, v := range h {
				r.Header[k] = v
			}
		})
		if resp.StatusCode == http.StatusSwitchingProtocols || len(s.node.seen) != 1 || s.node.seen[0].Header.Get("Upgrade") != "" {
			t.Errorf("%v: %d, the node got %v", h, resp.StatusCode, s.node.seen)
		}
	}
}

func TestDesktopStreamViewOnly(t *testing.T) {
	input := string(rfbKey) + string(rfbPointer) + string(rfbCut)
	s := newDeskServer(t, nil)
	c := s.mustWatch(s.link(`{"view_only":true}`).URL)
	for _, m := range []string{rfbHello, input, string(rfbUpdate) + input, string(rfbUpdate)} {
		if err := c.Write([]byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	seen := rfb38 + "\x01\x01" + string(rfbUpdate) + string(rfbUpdate)
	s.node.waitGot(t, seen)

	// Something no viewer says ends the connection.
	if err := c.Write([]byte{99}); err != nil {
		t.Fatal(err)
	}
	wantClosed(t, c, "not a message of a viewer")
	s.node.waitGot(t, seen)

	control := s.mustWatch(s.link(`{"view_only":false}`).URL)
	if err := control.Write([]byte(rfbHello + input)); err != nil {
		t.Fatal(err)
	}
	s.node.waitGot(t, seen+rfbHello+input)
}

func TestDesktopStreamForged(t *testing.T) {
	s := newDeskServer(t, nil)
	s.addDesk("sbother", "token", nil)
	link := s.link("").URL
	parts := strings.Split(strings.Split(link, "/")[5], ".")
	forge := func(i int, v string) string {
		p := append([]string{}, parts...)
		p[i] = v
		return strings.Replace(link, strings.Join(parts, "."), strings.Join(p, "."), 1)
	}
	sb, err := s.cfg.Store.GetSandbox(t.Context(), "sbdesk")
	if err != nil {
		t.Fatal(err)
	}
	old := s.streamToken(sb, streamLink{keyID: parts[0], expires: time.Now().Unix(), viewOnly: true})
	for name, l := range map[string]string{
		"control instead of view":   forge(2, "c"),
		"a mode that doesn't exist": forge(2, "x"),
		"a later expiry":            forge(1, "99999999999"),
		"another key":               forge(0, s.keyID("b")),
		"no signature":              forge(3, ""),
		"a preview token":           strings.Replace(link, strings.Join(parts, "."), s.previewToken("sbdesk", 6080, parts[0]), 1),
		"another sandbox":           strings.Replace(link, "sbdesk", "sbother", 1),
		"no sandbox":                strings.Replace(link, "sbdesk", "sbnone", 1),
		"expired":                   strings.Replace(link, strings.Join(parts, "."), old, 1),
	} {
		t.Run(name, func(t *testing.T) {
			s := *s
			ts := *s.testServer
			ts.t, s.testServer = t, &ts
			s.wantRefused(l)
		})
	}
	// And a link opens no preview.
	if resp := s.get("https://6080-sbdesk.safepit.test.local/?safepit_token="+strings.Join(parts, "."), nil); resp.StatusCode != 401 {
		t.Errorf("a link as a preview token: %d", resp.StatusCode)
	}
}

func TestDesktopStreamRevoke(t *testing.T) {
	s := newDeskServer(t, nil)
	view, control := s.link(`{}`).URL, s.link(`{"view_only":false}`).URL
	open := []*ws.Conn{s.mustWatch(view), s.mustWatch(view), s.mustWatch(control)}
	s.want(204, "a", "DELETE", "/v1/sandboxes/sbdesk/desktop/stream", "")
	for _, c := range open {
		wantClosed(t, c, "revoked")
	}
	s.wantRefused(view)
	s.wantRefused(control)

	// New links work, and go with the sandbox.
	c := s.mustWatch(s.link(`{}`).URL)
	s.want(204, "a", "DELETE", "/v1/sandboxes/sbdesk", "")
	wantClosed(t, c, "revoked")
	for deadline := time.Now().Add(10 * time.Second); s.viewers.count("sbdesk") > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("viewers are left behind")
		}
	}
}

// A link ends with the API key that made it, also an open one.
func TestDesktopStreamKeyRevoked(t *testing.T) {
	s := newDeskServer(t, func(c *Config) { c.TunnelKeyCheck = 20 * time.Millisecond })
	link := s.link("").URL
	c := s.mustWatch(link)
	if err := s.cfg.Store.RevokeAPIKey(t.Context(), s.keyID("a"), time.Now()); err != nil {
		t.Fatal(err)
	}
	wantClosed(t, c, "revoked")
	s.wantRefused(link)
}

func TestDesktopStreamExpires(t *testing.T) {
	s := newDeskServer(t, nil)
	sb, err := s.cfg.Store.GetSandbox(t.Context(), "sbdesk")
	if err != nil {
		t.Fatal(err)
	}
	tok := s.streamToken(sb, streamLink{keyID: s.keyID("a"), expires: time.Now().Unix() + 3, viewOnly: true})
	c := s.mustWatch(s.PreviewURL("sbdesk", 6080) + strings.TrimPrefix(streamPath, "/") + tok + "/")
	wantClosed(t, c, "expired")
}

func TestDesktopStreamTooManyViewers(t *testing.T) {
	s := newDeskServer(t, nil)
	link := s.link("").URL
	for range maxStreamViewers {
		s.viewers.add("sbdesk")
	}
	var se *ws.StatusError
	if _, err := s.watch(link); !errors.As(err, &se) || se.Response.StatusCode != http.StatusTooManyRequests {
		t.Errorf("one viewer too many: %v", err)
	}
}

// ---- the desktop over REST and MCP ----

// A guest-agent from before the desktop answers with the 404 of its mux.
func TestDesktopOldGuest(t *testing.T) {
	s := newMCPServer(t) // its node knows no path at all
	for _, op := range []string{"GET status", "GET screenshot", "POST start", "POST action"} {
		method, name, _ := strings.Cut(op, " ")
		if body := s.want(501, "a", method, "/v1/sandboxes/sb1/desktop/"+name, "{}"); !strings.Contains(body, "older guest-agent") {
			t.Errorf("%s: %s", op, body)
		}
	}
	if text, failed := s.tool("a", "/mcp/sb1", "desktop_screenshot", `{}`); !failed || !strings.Contains(text, "older guest-agent") {
		t.Errorf("desktop_screenshot: %s", text)
	}
}

func TestDesktopTools(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), "pixels"...)
	var started bool
	var acts []string
	s := newTestServer(t, store.NewMemory(), nil)
	s.addSandbox("sb1", "a")
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op, ok := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/sb1/guest/v1/desktop/")
		switch {
		case !ok:
			http.NotFound(w, r)
		case op == "start":
			started = true
			writeJSON(w, 200, proto.DesktopStatus{Running: true})
		case !started:
			writeJSON(w, 409, proto.Error{Error: "the desktop is not running"})
		case op == "screenshot":
			w.Write(png)
		case op == "action":
			b, _ := io.ReadAll(r.Body)
			acts = append(acts, string(b))
			if strings.Contains(string(b), "bad") {
				writeJSON(w, 400, proto.Error{Error: "unknown key"})
				return
			}
			writeJSON(w, 200, proto.Point{X: 3, Y: 4})
		}
	}))
	s.addKey("bound", nil, "sb1")

	for _, tc := range []struct{ key, path, id string }{{"a", "/mcp/sb1", ""}, {"bound", "/mcp/sb1", ""}, {"a", "/mcp", `"sandbox_id":"sb1"`}} {
		started, acts = false, nil
		a := s.mcp(tc.path, mcpReq{method: "tools/call", params: `{"name":"desktop_screenshot","arguments":{` + tc.id + `}}`,
			header: map[string]string{"Authorization": "Bearer " + s.keys[tc.key]}})
		content, _ := a.Result["content"].([]any)
		if len(content) != 1 || a.Result["isError"] != false {
			t.Fatalf("%s as %s: %s", tc.path, tc.key, a.body)
		}
		if img := content[0].(map[string]any); img["type"] != "image" || img["mimeType"] != "image/png" || img["data"] != base64.StdEncoding.EncodeToString(png) || !started {
			t.Errorf("%s as %s: %v, started %v", tc.path, tc.key, img, started)
		}
		if tc.id != "" {
			tc.id += ","
		}
		for _, call := range []struct{ tool, args, want string }{
			{"desktop_click", `"x":3,"y":0,"button":"right","double":true`, `{"action":"click","x":3,"y":0,"button":"right","double":true}`},
			{"desktop_type", `"text":"a \"b\" ș"`, `{"action":"type","text":"a \"b\" ș"}`},
			{"desktop_press", `"keys":["ctrl","l"]`, `{"action":"press","keys":["ctrl","l"]}`},
			{"desktop_scroll", `"direction":"down"`, `{"action":"scroll","direction":"down"}`},
			{"desktop_open", `"url":"https://x.example"`, `{"action":"open","url":"https://x.example"}`},
		} {
			acts = nil
			text, failed := s.tool(tc.key, tc.path, call.tool, "{"+tc.id+call.args+"}")
			if failed || len(acts) != 1 || acts[0] != call.want {
				t.Errorf("%s: %q, the desktop got %q, want %s", call.tool, text, acts, call.want)
			}
		}
		acts = nil
		if text, failed := s.tool(tc.key, tc.path, "desktop_open", "{"+tc.id+`"url":"https://x.example","action":"type"}`); !failed || len(acts) != 0 {
			t.Errorf("a tool that names another action: %q, the desktop got %q", text, acts)
		}
		if text, failed := s.tool(tc.key, tc.path, "desktop_press", "{"+tc.id+`"keys":["bad"]}`); !failed || !strings.Contains(text, "unknown key") {
			t.Errorf("a bad key: %q", text)
		}
	}
	// Somebody else's sandbox is not there.
	if text, failed := s.tool("b", "/mcp", "desktop_screenshot", `{"sandbox_id":"sb1"}`); !failed || !strings.Contains(text, "not found") {
		t.Errorf("as another owner: %q", text)
	}
}

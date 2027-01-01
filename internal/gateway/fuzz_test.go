package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// pipeListener serves HTTP over in-memory connections: the fuzz targets make
// thousands of requests a second, more than there are local ports.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	ours, theirs := net.Pipe()
	select {
	case l.conns <- theirs:
		return ours, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

const (
	fuzzNodeToken     = "spn_fuzz-node-secret"
	fuzzJoinToken     = "fuzz-join-secret"
	fuzzPreviewSecret = "fuzz-preview-secret"
	fuzzNodeURL       = "http://node.fuzz.internal:7070"
)

// fuzzGateway is a gateway behind a real HTTP server, with one node. Owner "a"
// has the sandboxes sba, sbt (token previews) and sbl (lost), owner "b" has
// sbvictim.
type fuzzGateway struct {
	*testServer
	front *pipeListener
	logs  *syncBuffer // the HTTP server's own log: panics end there
	mu    sync.Mutex
	seen  []*http.Request // what reached the node
}

func newFuzzGateway(t testing.TB) *fuzzGateway {
	t.Helper()
	g := &fuzzGateway{front: newPipeListener(), logs: &syncBuffer{}}
	g.testServer = newTestServer(t, pickyStore{store.NewMemory()}, func(c *Config) {
		c.JoinToken, c.PreviewSecret = fuzzJoinToken, fuzzPreviewSecret
		c.DefaultTemplate = "base"
	})
	ctx := context.Background()
	now := time.Now().UTC()
	if err := g.cfg.Store.UpsertNode(ctx, store.Node{
		ID: "n1", URL: fuzzNodeURL, Runtime: "local", State: "ready", Capacity: 1000,
		TokenHash: store.HashKey(fuzzNodeToken), LastHeartbeat: now, TokenIssuedAt: now, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	back := newPipeListener()
	nc := newNodeConn("n1", fuzzNodeToken, fuzzNodeURL)
	nc.log = g.log
	nc.client.Transport.(*http.Transport).DialContext = back.dial
	g.nodes.put(nc)
	for _, sb := range []store.Sandbox{
		{ID: "sba", OwnerID: "a", State: proto.StateRunning, PreviewAuth: "public"},
		{ID: "sbt", OwnerID: "a", State: proto.StateRunning, PreviewAuth: "token"},
		{ID: "sbl", OwnerID: "a", State: proto.StateLost, PreviewAuth: "public"},
		{ID: "sbvictim", OwnerID: "b", State: proto.StateRunning, PreviewAuth: "token"},
	} {
		sb.TemplateID, sb.NodeID, sb.Runtime = "base", "n1", "local"
		if err := g.cfg.Store.CreateSandbox(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	quiet := log.New(g.logs, "", 0)
	node := &http.Server{Handler: http.HandlerFunc(g.serveNode), ErrorLog: quiet}
	api := &http.Server{Handler: g.Handler(), ErrorLog: quiet}
	go node.Serve(back)
	go api.Serve(g.front)
	t.Cleanup(func() { api.Close(); node.Close() })
	return g
}

// serveNode answers every call the gateway makes to a node with success.
func (g *fuzzGateway) serveNode(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.seen = append(g.seen, r.Clone(context.Background()))
	g.mu.Unlock()
	if r.Header.Get("Upgrade") != "" && strings.Contains(r.URL.Path, "/preview/") {
		w.Header().Set("Upgrade", r.Header.Get("Upgrade"))
		w.Header().Set("Connection", "Upgrade")
		w.WriteHeader(http.StatusSwitchingProtocols)
		c, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			c.Close()
		}
		return
	}
	io.Copy(io.Discard, r.Body)
	switch p := r.URL.Path; {
	case strings.Contains(p, "/files/list"), strings.HasSuffix(p, "/procs"):
		io.WriteString(w, "[]")
	case strings.Contains(p, "/guest/"), strings.Contains(p, "/preview/"):
		io.WriteString(w, "{}")
	case r.Method == http.MethodPost, r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(proto.NodeSandbox{State: proto.StateRunning, Runtime: "local"})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// nodeCalls returns what reached the node since the last time.
func (g *fuzzGateway) nodeCalls() []*http.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := g.seen
	g.seen = nil
	return seen
}

type rawAnswer struct {
	*http.Response
	body   string
	target string
}

// cleaned reports that the answer is the router's redirect to the clean form
// of the very path the client asked for, which tells it nothing new.
func (a rawAnswer) cleaned() bool {
	u, err := url.ParseRequestURI(a.target)
	to, lerr := url.Parse(a.Header.Get("Location"))
	return err == nil && lerr == nil && a.StatusCode/100 == 3 && to.Host == "" &&
		strings.TrimSuffix(to.Path, "/") == strings.TrimSuffix(path.Clean("/"+u.Path), "/")
}

// send writes one HTTP/1.1 request exactly as given and reads the answer. ok
// is false when the HTTP server refused the request before the gateway saw it.
// header is a block of "Name: value" lines; what would change the request's
// framing is left out, since the client would then be the one that hangs.
func (g *fuzzGateway) send(t testing.TB, method, target, host, header, body string) (ans rawAnswer, ok bool) {
	t.Helper()
	if strings.ContainsAny(method+target+host, " \r\n") || method == "" || target == "" || method == http.MethodConnect {
		return ans, false
	}
	var req strings.Builder
	req.WriteString(method + " " + target + " HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n")
	for line := range strings.SplitSeq(header, "\n") {
		line = strings.TrimSuffix(line, "\r")
		name, _, found := strings.Cut(line, ":")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "content-length", "transfer-encoding", "expect", "host", "":
			continue
		}
		if !found || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		req.WriteString(line + "\r\n")
	}
	req.WriteString("\r\n" + body)

	c, err := g.front.dial(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	go io.WriteString(c, req.String()) // the server may answer before it read it all
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if logs := g.logs.take(); strings.Contains(logs, "panic") {
		t.Fatalf("the gateway panicked:\n%s", logs)
	}
	if err != nil {
		t.Fatalf("%s %q (Host %q): no answer: %v", method, target, host, err)
	}
	if resp.StatusCode == http.StatusSwitchingProtocols && resp.Header.Get("Upgrade") == tunnelUpgrade {
		return rawAnswer{resp, "", target}, true // the gateway waits for the node to speak
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil && resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("%s %q (Host %q): answer cut short: %v", method, target, host, err)
	}
	ans = rawAnswer{resp, string(b), target}
	// net/http's own answers to requests it can't parse.
	if resp.StatusCode == http.StatusBadRequest && strings.HasPrefix(ans.body, "400 Bad Request") ||
		resp.StatusCode == http.StatusRequestHeaderFieldsTooLarge ||
		resp.StatusCode == http.StatusNotImplemented {
		return ans, false
	}
	return ans, true
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// checkAnswer holds for every answer to a client, whatever it sent.
func (g *fuzzGateway) checkAnswer(t testing.TB, ans rawAnswer) {
	t.Helper()
	if ans.StatusCode >= 500 {
		t.Errorf("status %d for bad input: %s", ans.StatusCode, ans.body)
	}
	var head bytes.Buffer
	ans.Header.Write(&head)
	for what, secret := range map[string]string{
		"node token": fuzzNodeToken, "join token": fuzzJoinToken, "preview secret": fuzzPreviewSecret,
		"other owner's key": g.keys["b"], "node address": "node.fuzz.internal", "internal path": "/internal/v1/",
		"stack trace": "goroutine ", "key hash": store.HashKey(g.keys["a"]),
	} {
		if what == "internal path" && ans.cleaned() {
			continue
		}
		if strings.Contains(ans.body, secret) || strings.Contains(head.String(), secret) {
			t.Errorf("the answer shows the %s: %d\n%s%s", what, ans.StatusCode, head.String(), ans.body)
		}
	}
}

// checkNodeCall holds for every request the gateway sends to a node: it stays
// on one of the given sandboxes, whatever way the node's router reads the path.
func checkNodeCall(t testing.TB, r *http.Request, sandboxes ...string) {
	t.Helper()
	if r.Header.Get(proto.HeaderNodeToken) != fuzzNodeToken || len(r.Header.Values(proto.HeaderNodeToken)) != 1 {
		t.Errorf("node called with token %q", r.Header.Values(proto.HeaderNodeToken))
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" {
		t.Error("the API key was sent to the node")
	}
	p := r.URL.Path
	if clean := path.Clean(p); clean != strings.TrimSuffix(p, "/") {
		t.Errorf("path sent to the node is not clean: %q", p)
	}
	if r.URL.RawPath != "" && strings.Contains(strings.ToLower(r.URL.RawPath), "%2f") {
		t.Errorf("path sent to the node has an escaped slash: %q", r.URL.RawPath)
	}
	rest, ok := strings.CutPrefix(p, "/internal/v1/sandboxes")
	if !ok {
		t.Errorf("the node was asked for %q", p)
		return
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	if id == "" || id == "restore" {
		return
	}
	for _, sb := range sandboxes {
		if id == sb {
			return
		}
	}
	t.Errorf("the node was asked for sandbox %q (%s)", id, p)
}

func (g *fuzzGateway) checkVictim(t testing.TB) {
	t.Helper()
	sb, err := g.cfg.Store.GetSandbox(context.Background(), "sbvictim")
	if err != nil || sb.State != proto.StateRunning || sb.OwnerID != "b" {
		t.Errorf("the other owner's sandbox changed: %+v, %v", sb, err)
	}
	list, err := g.cfg.Store.ListSandboxes(context.Background(), "b")
	if err != nil || len(list) != 1 {
		t.Errorf("the other owner has %d sandboxes, %v", len(list), err)
	}
}

// FuzzREST sends any request to the API host, as owner "a" or without a valid
// key.
func FuzzREST(f *testing.F) {
	for _, r := range [][4]string{
		{"POST", "/v1/sandboxes", "Content-Type: application/json", `{"template":"base","timeout_sec":60,"metadata":{"a":"b"}}`},
		{"POST", "/v1/sandboxes", "Content-Type: text/plain\nContent-Type: a/b", `{"template":"base","template":"nope","timeout_sec":1e3}`},
		{"POST", "/v1/sandboxes", "", `{"vcpus":-1,"memory_mib":9223372036854775807,"egress":{"allow_domains":["*"]}} trailing`},
		{"GET", "/v1/sandboxes", "X-API-Key: x", ""},
		{"GET", "/v1/sandboxes/sba", "Accept: */*", ""},
		{"DELETE", "/v1/sandboxes/sba", "", ""},
		{"GET", "/v1/sandboxes/sbvictim", "", ""},
		{"GET", "/v1/sandboxes/sb%00a", "", ""},
		{"GET", "/v1/sandboxes/sbl", "", ""},
		{"POST", "/v1/sandboxes/sbl/exec", "", `{"shell":"id"}`},
		{"POST", "/v1/sandboxes/sba/pause", "", ""},
		{"POST", "/v1/sandboxes/sba/resume", "", "{}"},
		{"POST", "/v1/sandboxes/sba/fork", "", `{"metadata":{"x":"y"}}`},
		{"PUT", "/v1/sandboxes/sba/egress", "", `{"allow_domains":null,"credentials":[{"domain":"a.b","header":"H","value":"v"}]}`},
		{"GET", "/v1/sandboxes/sbt/preview/8080", "", ""},
		{"GET", "/v1/sandboxes/sbt/preview/%2B80", "", ""},
		{"POST", "/v1/sandboxes/sba/exec", "Connection: X-Safepit-Node-Token", `{"shell":"id"}`},
		{"GET", "/v1/sandboxes/sba/status", "", ""},
		{"GET", "/v1/sandboxes/sba/files?path=/etc/passwd&path=..", "", ""},
		{"PUT", "/v1/sandboxes/sba/files?path=%2F..%2Fx;y", "", "data"},
		{"GET", "/v1/sandboxes/sba/files/list?path=.", "X-Safepit-Node-Token: x\nX-Safepit-Node-Token: y", ""},
		{"GET", "/v1/sandboxes/sba/procs", "", ""},
		{"POST", "/v1/sandboxes/sba/procs/12/kill", "", ""},
		{"POST", "/v1/sandboxes/sba/procs/..%2F..%2F..%2F..%2Fsbvictim%2Fguest%2Fv1%2Fprocs%2F1/kill", "", ""},
		{"GET", "//v1/../v1/sandboxes", "", ""},
		{"GET", "http://api.test.local/v1/sandboxes", "", ""},
		{"OPTIONS", "*", "", ""},
		{"GET", "/healthz", "", ""},
		{"GET", "/mcp/sba", "", ""},
		{"POST", "/internal/v1/nodes/register", "Authorization: Bearer x", `{"id":"n1"}`},
		{"POST", "/internal/v1/nodes/n1/heartbeat", "Authorization: Bearer x", `{}`},
		{"GET", "/internal/v1/nodes/n1/tunnel", "Upgrade: safepit-tunnel\nConnection: Upgrade", ""},
		{"POST", "/relay/n1/internal/v1/sandboxes", "X-Safepit-Cluster-Secret: ", ""},
	} {
		f.Add(r[0], r[1], r[2], r[3], true)
	}
	f.Add("DELETE", "/v1/sandboxes/sba", "", "", false)
	f.Fuzz(func(t *testing.T, method, target, header, body string, key bool) {
		g := newFuzzGateway(t)
		if key {
			header = "Authorization: Bearer " + g.keys["a"] + "\n" + header
		}
		ans, ok := g.send(t, method, target, "api.test.local", header, body)
		if !ok {
			return
		}
		g.checkAnswer(t, ans)
		g.checkVictim(t)
		calls := g.nodeCalls()
		if !key && len(calls) > 0 {
			t.Errorf("a request without a valid key reached the node: %s %s", calls[0].Method, calls[0].URL)
		}
		mine := []string{"sba", "sbt"}
		list, err := g.cfg.Store.ListSandboxes(context.Background(), "a")
		if err != nil {
			t.Fatal(err)
		}
		for _, sb := range list {
			if sb.State == proto.StateCreating {
				t.Errorf("sandbox left in creating: %+v", sb)
			}
			mine = append(mine, sb.ID)
		}
		for _, c := range calls {
			checkNodeCall(t, c, mine...)
		}
	})
}

// FuzzMCP sends any body to a sandbox's MCP endpoint, whole or as a tool's
// arguments; the arguments of a "global" tool go to /mcp.
func FuzzMCP(f *testing.F) {
	for _, b := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":{"a":[1]},"id":2,"method":"nope","params":[]}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, ``, `null`, `{`,
		`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`,
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":` + mcpTestMeta + `}}`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/list","params":{"_meta":` + mcpTestMeta + `}}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping","params":{"_meta":` + mcpTestMeta + `}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"` + metaVersion + `":"2099-01-01"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"` + metaVersion + `":7}}}`,
	} {
		f.Add(b, "")
	}
	for name, args := range map[string]string{
		"exec":            `{"command":"id","cwd":"/","timeout_ms":-1}`,
		"read_file":       `{"path":"../../x?y#z%2f"}`,
		"write_file":      `{"path":"a\u0000b","content":"x"}`,
		"list_files":      `{"path":""}`,
		"get_preview_url": `{"port":65536}`,
		"nope":            `null`,
	} {
		f.Add(args, name)
		f.Add(args, "stateless "+name)
	}
	for name, args := range map[string]string{
		"resize_sandbox": `{"sandbox_id":"sb1","vcpus":-1,"revert_after_sec":1e9}`,
		"create_sandbox": `{"template":"x","timeout_sec":-1,"metadata":{"a":"\u0000"}}`,
		"list_sandboxes": `{"x":1}`,
		"fork_sandbox":   `{"sandbox_id":"sbvictim"}`,
		"stop_sandbox":   `{"sandbox_id":"../sbvictim"}`,
		"exec":           `{"sandbox_id":"sbt","command":"id"}`,
		"read_file":      `{"sandbox_id":"sbt/../sbvictim","path":"x"}`,
	} {
		f.Add(args, "global "+name)
	}
	f.Fuzz(func(t *testing.T, body, tool string) {
		path, mine := "/mcp/sbt", []string{"sbt"}
		if tool != "" {
			if !json.Valid([]byte(body)) {
				return
			}
			name, global := strings.CutPrefix(tool, "global ")
			if global {
				path = "/mcp"
			}
			name, stateless := strings.CutPrefix(name, "stateless ")
			meta := ""
			if stateless || global {
				meta = `,"_meta":` + mcpTestMeta
			}
			body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":` + string(mustJSON(name)) + `,"arguments":` + body + meta + `}}`
		}
		// The headers a client of the stateless protocol sends with this body.
		var sent struct {
			Method string
			Params struct {
				Name string
				Meta map[string]any `json:"_meta"`
			}
		}
		headers := ""
		if json.Unmarshal([]byte(body), &sent); sent.Params.Meta[metaVersion] != nil {
			headers = fmt.Sprintf("\nMCP-Protocol-Version: %v\nMcp-Method: %s\nMcp-Name: =?base64?%s?=", sent.Params.Meta[metaVersion],
				strings.Map(func(r rune) rune {
					if r < ' ' || r > '~' {
						return -1
					}
					return r
				}, sent.Method), base64.StdEncoding.EncodeToString([]byte(sent.Params.Name)))
		}
		g := newFuzzGateway(t)
		ans, ok := g.send(t, "POST", path, "api.test.local", "Authorization: Bearer "+g.keys["a"]+headers, body)
		if !ok {
			t.Fatalf("refused: %d %s", ans.StatusCode, ans.body)
		}
		g.checkAnswer(t, ans)
		g.checkVictim(t)
		if path == "/mcp" {
			mine = append(mine, "sba")
			list, err := g.cfg.Store.ListSandboxes(context.Background(), "a")
			if err != nil {
				t.Fatal(err)
			}
			for _, sb := range list {
				if sb.State == proto.StateCreating {
					t.Errorf("sandbox left in creating: %+v", sb)
				}
				mine = append(mine, sb.ID)
			}
		}
		for _, c := range g.nodeCalls() {
			checkNodeCall(t, c, mine...)
		}
		if ans.StatusCode == http.StatusAccepted {
			return
		}
		var resp struct {
			JSONRPC string           `json:"jsonrpc"`
			ID      json.RawMessage  `json:"id"`
			Result  *json.RawMessage `json:"result"`
			Error   *rpcError        `json:"error"`
		}
		if err := json.Unmarshal([]byte(ans.body), &resp); err != nil {
			t.Fatalf("answer is not JSON: %v: %q", err, ans.body)
		}
		refused := resp.Error != nil && (ans.StatusCode == http.StatusBadRequest || ans.StatusCode == http.StatusNotFound)
		if ans.StatusCode != http.StatusOK && !refused || resp.JSONRPC != "2.0" || (resp.Result == nil) == (resp.Error == nil) || len(resp.ID) == 0 {
			t.Errorf("not a JSON-RPC answer: %d %s", ans.StatusCode, ans.body)
		}
	})
}

// FuzzPreview sends any request to a preview host. where says how the request
// carries the sandbox's valid token: not at all, in the query or in the cookie.
func FuzzPreview(f *testing.F) {
	for _, s := range []struct {
		label, target, header string
		where                 uint8
	}{
		{"8080-sba", "/", "", 0},
		{"8080-sbt", "/a//b/../c%2Fd?x=1&x=2", "", 2},
		{"8080-sbt", "//evil.example/x?safepit_token=TOKEN", "", 0},
		{"8080-sbt", "/%5Cevil.example?safepit_token=TOKEN", "", 0},
		{"8080-sbt", "/%2F%2Fevil.example/..//?safepit%5Ftoken=TOKEN&a=;", "", 0},
		{"8080-sbt", "/?a=1;safepit_token=TOKEN", "", 2},
		{"8080-sbt", "/?q=%zz&safepit_token=", "Cookie: a=b; safepit_preview=TOKEN; c", 0},
		{"8080-sbt", "/ws", "Upgrade: websocket\nConnection: Upgrade\nSec-WebSocket-Key: x", 2},
		{"8081-sbt", "/", "Cookie: safepit_preview=TOKEN", 0},
		{"8080-sbvictim", "/?safepit_token=TOKEN", "", 0},
		{"8080-sbl", "/", "", 0},
		{"+80-sba", "/", "X-Safepit-Preview-Path: /x\nConnection: X-Safepit-Preview-Path", 0},
		{"080-sba", "/", "X-Forwarded-For: 1.2.3.4\nForwarded: for=x", 0},
		{"99999-sba", "/", "", 0},
		{"22-sba", "/", "", 0},
	} {
		f.Add(s.label, s.target, s.header, s.where)
	}
	f.Fuzz(func(t *testing.T, label, target, header string, where uint8) {
		g := newFuzzGateway(t)
		tok := g.previewToken("sbt", 8080, g.keyID("a"))
		target = strings.ReplaceAll(target, "TOKEN", tok)
		header = strings.ReplaceAll(header, "TOKEN", tok)
		switch where {
		case 1:
			if strings.Contains(target, "?") {
				target += "&safepit_token=" + tok
			} else {
				target += "?safepit_token=" + tok
			}
		case 2:
			header += "\nCookie: safepit_preview=" + tok
		}
		host := label + ".safepit.test.local"
		ans, ok := g.send(t, "GET", target, host, header, "")
		if !ok {
			return
		}
		port, id, isPreview := ParsePreviewHost(host, "test.local")
		if !isPreview {
			return
		}
		g.checkAnswer(t, ans)
		g.checkVictim(t)
		calls := g.nodeCalls()
		carried := strings.Contains(target, tok) || strings.Contains(header, tok)
		if len(calls) > 0 && id != "sba" && !(id == "sbt" && port == 8080 && carried) {
			t.Errorf("a preview of %s:%d was opened without its token", id, port)
		}
		if len(calls) > 0 && port == 22 {
			t.Errorf("a preview of port 22 of %s was opened", id)
		}
		for _, c := range calls {
			checkNodeCall(t, c, id)
			if !strings.HasPrefix(c.URL.Path, "/internal/v1/sandboxes/"+id+"/preview/"+strconv.Itoa(port)+"/") {
				t.Errorf("preview of %s:%d went to %q", id, port, c.URL.Path)
			}
			if len(c.Header.Values(proto.HeaderPreviewPath)) != 1 {
				t.Errorf("the node got the preview paths %q", c.Header.Values(proto.HeaderPreviewPath))
			}
			if id == "sbt" && tokenReachesApp(c, tok) {
				t.Errorf("the app was sent the preview token: %s %v", c.URL, c.Header["Cookie"])
			}
		}
		if ans.StatusCode == http.StatusFound && len(calls) == 0 {
			checkOwnRedirect(t, host, ans.Header.Get("Location"), tok)
		}
	})
}

// tokenReachesApp reports whether the app can read the token under the names
// the gateway gives it.
func tokenReachesApp(r *http.Request, tok string) bool {
	if q, _ := url.ParseQuery(r.URL.RawQuery); q.Has("safepit_token") {
		return true
	}
	for _, c := range r.Cookies() {
		if c.Name == previewCookieName {
			return true
		}
	}
	return false
}

// checkOwnRedirect follows Location the way a browser does.
func checkOwnRedirect(t testing.TB, host, loc, tok string) {
	t.Helper()
	// Browsers read "\" as "/" and drop tabs and newlines.
	seen := strings.NewReplacer("\\", "/", "\t", "", "\n", "", "\r", "").Replace(loc)
	base := &url.URL{Scheme: "https", Host: host, Path: "/"}
	u, err := base.Parse(seen)
	if err != nil {
		t.Errorf("redirect to %q: %v", loc, err)
		return
	}
	if u.Host != host || u.Scheme != "https" || !strings.HasPrefix(seen, "/") || strings.HasPrefix(seen, "//") {
		t.Errorf("redirect to %q leaves the host", loc)
	}
	if u.Query().Has("safepit_token") {
		t.Errorf("redirect to %q still has the token", loc)
	}
}

// FuzzNodeRoutes sends any request to the node routes, with each kind of token
// a caller can hold. A token changes only what it is for.
func FuzzNodeRoutes(f *testing.F) {
	const tunnelToken = "spn_fuzz-tunnel-node"
	const (
		none = iota
		n1Bearer
		n2Bearer
		joinBearer
		usesBearer
		apiKey
		n1Header
		n2Header
		whos
	)
	for _, r := range [][4]string{
		{"POST", "/internal/v1/nodes/register", "", `{"id":"n1","url":"http://10.0.0.1:7070","capacity":4}`},
		{"POST", "/internal/v1/nodes/register", "Content-Type: a/b", `{"id":"n3","runtime":"local","capacity":1e3,"sandbox_ids":[]}`},
		{"POST", "/internal/v1/nodes/register", "", `{"id":"n2","id":"n1","sandbox_ids":["sba","sba",""]}`},
		{"POST", "/internal/v1/nodes/register", "", `{"id":"a/b","url":"http://u:p@h/"}`},
		{"POST", "/internal/v1/nodes/register", "", `{"id":"\u0000","capacity":-9223372036854775808}`},
		{"POST", "/internal/v1/nodes/n1/heartbeat", "", `{"sandboxes":3,"cpu_template":"T2","sandbox_ids":[]}`},
		{"POST", "/internal/v1/nodes/n2/heartbeat", "", `{"sandboxes":-1,"sandbox_ids":["sbvictim"]}`},
		{"POST", "/internal/v1/nodes/n2/heartbeat", "", `[`},
		{"POST", "/internal/v1/nodes/n%31/heartbeat", "", ``},
		{"GET", "/internal/v1/nodes/n1/tunnel", "Upgrade: safepit-tunnel\nConnection: Upgrade", ""},
		{"GET", "/internal/v1/nodes/n2/tunnel", "Upgrade: safepit-tunnel\nConnection: Upgrade", ""},
		{"GET", "/internal/v1/nodes/n2/tunnel", "Upgrade: websocket\nConnection: Upgrade", ""},
		{"GET", "/relay/n1/internal/v1/held", "", ""},
	} {
		for who := uint8(0); who < whos; who++ {
			f.Add(r[0], r[1], r[2], r[3], who)
		}
	}
	f.Fuzz(func(t *testing.T, method, target, header, body string, who uint8) {
		// A node that registers with a URL and a list is called back there;
		// the fuzzer must not pick addresses to call.
		var reg proto.RegisterNodeRequest
		if json.NewDecoder(strings.NewReader(body)).Decode(&reg); reg.URL != "" && reg.SandboxIDs != nil {
			return
		}
		g := newFuzzGateway(t)
		ctx := t.Context()
		now := time.Now().UTC()
		if err := g.cfg.Store.UpsertNode(ctx, store.Node{
			ID: "n2", Runtime: "local", State: "ready", Capacity: 1, TokenHash: store.HashKey(tunnelToken),
			LastHeartbeat: now, TokenIssuedAt: now, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		g.nodes.put(g.newNodeConn("n2", tunnelToken, ""))
		joins := g.cfg.Store.(store.JoinTokenStore)
		if err := joins.CreateJoinToken(ctx, store.JoinToken{ID: "jt_1", TokenHash: store.HashKey("spj_uses"), MaxUses: 1, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		who %= whos
		if own := [whos]string{
			n1Bearer: "Authorization: Bearer " + fuzzNodeToken, n2Bearer: "Authorization: Bearer " + tunnelToken,
			joinBearer: "Authorization: Bearer " + fuzzJoinToken, usesBearer: "Authorization: Bearer spj_uses",
			apiKey:   "Authorization: Bearer " + g.keys["a"],
			n1Header: proto.HeaderNodeToken + ": " + fuzzNodeToken, n2Header: proto.HeaderNodeToken + ": " + tunnelToken,
		}[who]; own != "" {
			header = own + "\n" + header
		}
		before := g.nodeRows(t)
		ans, ok := g.send(t, method, target, "api.test.local", header, body)
		if !ok {
			return
		}
		g.checkAnswer(t, ans)
		g.checkVictim(t)
		changed := map[string]bool{}
		after := g.nodeRows(t)
		for id, n := range after {
			changed[id] = !reflect.DeepEqual(n, before[id])
		}
		for id := range before {
			if _, ok := after[id]; !ok {
				t.Errorf("node %s is gone", id)
			}
		}
		join := who == joinBearer || who == usesBearer
		for id, c := range changed {
			switch {
			case !c, id == "n1" && (who == n1Bearer || who == n1Header), id == "n2" && (who == n2Bearer || who == n2Header):
			case join && id != "n1" && id != "n2": // both are online: only their own token may replace them
			default:
				t.Errorf("caller %d changed node %s: %d %s", who, id, ans.StatusCode, ans.body)
			}
		}
		list, err := joins.ListJoinTokens(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("join tokens: %v, %v", list, err)
		}
		want := 0
		if who == usesBearer && len(after) > len(before) {
			want = 1
		}
		if list[0].Uses != want {
			t.Errorf("join token used %d times, want %d (%d %s)", list[0].Uses, want, ans.StatusCode, ans.body)
		}
	})
}

func (g *fuzzGateway) nodeRows(t testing.TB) map[string]store.Node {
	t.Helper()
	list, err := g.cfg.Store.ListNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]store.Node{}
	for _, n := range list {
		rows[n.ID] = n
	}
	return rows
}

// FuzzPreviewToken: only the exact token of a sandbox, port and live key opens
// a preview.
func FuzzPreviewToken(f *testing.F) {
	f.Add("", 0, "sbt", 8080)
	f.Add("x", 3, "sbt", 8080)
	f.Add("", 0, "sbt", 8081)
	f.Add("", 0, "sbvictim", 8080)
	f.Add(".", 70, "sbt", 8080)
	s := newTestServer(f, store.NewMemory(), func(c *Config) { c.PreviewSecret = fuzzPreviewSecret })
	real := s.previewToken("sbt", 8080, s.keyID("a"))
	f.Fuzz(func(t *testing.T, replace string, at int, id string, port int) {
		tok := real
		if at >= 0 && at <= len(real) { // replace part of the real token
			tok = real[:at] + replace
			if end := at + len(replace); end < len(real) && replace != "" {
				tok += real[end:]
			} else if replace == "" && at == 0 {
				tok = real
			}
		} else {
			tok = replace
		}
		ok, err := s.validPreviewToken(t.Context(), id, port, tok)
		if err != nil {
			t.Fatal(err)
		}
		if want := tok == real && id == "sbt" && port == 8080; ok != want {
			t.Errorf("token %q for %s:%d valid = %v, want %v", tok, id, port, ok, want)
		}
	})
}

// FuzzPreviewHost: a host that parses names one sandbox and one port, and its
// canonical form parses to the same.
func FuzzPreviewHost(f *testing.F) {
	for _, h := range []string{"8080-sba.safepit.test.local", "8080-SBA.safepit.TEST.local:443", "+80-sba.safepit.test.local", "080-sba.safepit.test.local",
		"80-a-b.safepit.test.local", "80-.safepit.test.local", "80-a.b.safepit.test.local", "[::1]:80", "80-sba.safepit.test.local.", "80-\u212a.safepit.test.local"} {
		f.Add(h)
	}
	f.Fuzz(func(t *testing.T, host string) {
		if strings.ContainsFunc(host, func(c rune) bool { return c <= ' ' || c > '~' }) {
			return // the HTTP server refuses it before any handler
		}
		port, id, ok := ParsePreviewHost(host, "test.local")
		if !ok {
			return
		}
		if port < 1 || port > 65535 || id == "" || strings.ContainsAny(id, ".") {
			t.Fatalf("%q parsed as %d, %q", host, port, id)
		}
		h := host
		if x, _, err := net.SplitHostPort(host); err == nil {
			h = x
		}
		if canon := strconv.Itoa(port) + "-" + id + ".safepit.test.local"; !strings.EqualFold(h, canon) {
			t.Errorf("%q is a second name of %q", h, canon)
		}
	})
}

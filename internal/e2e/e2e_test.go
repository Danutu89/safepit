// Package e2e runs the whole stack in one process: gateway + node (local
// runtime, reached through the outbound tunnel exactly like `sp join`) +
// one guest-agent per sandbox on Unix sockets. No KVM, no root: it runs on
// macOS with `go test ./...`.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

type api struct {
	t    *testing.T
	base string
	key  string
	hc   *http.Client
}

func (a *api) do(method, path string, in, out any) int {
	a.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+path, body)
	req.Header.Set("Authorization", "Bearer "+a.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s %s: decode %q: %v", method, path, b, err)
		}
	}
	return resp.StatusCode
}

func (a *api) sandbox(id string) *guest.Client {
	return &guest.Client{
		Base:   a.base + "/v1/sandboxes/" + id,
		Public: true,
		HTTP:   a.hc,
		Header: http.Header{"Authorization": {"Bearer " + a.key}},
	}
}

func (a *api) mcp(id string, method string, params any) map[string]any {
	a.t.Helper()
	var out struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	code := a.do("POST", "/mcp/"+id, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, &out)
	if code != 200 || out.Error != nil {
		a.t.Fatalf("mcp %s: http %d err %+v", method, code, out.Error)
	}
	return out.Result
}

func toolText(res map[string]any) string {
	c := res["content"].([]any)
	return c[0].(map[string]any)["text"].(string)
}

func start(t *testing.T, cfg app.Config) (*app.App, *api) {
	t.Helper()
	cfg.Role = "all"
	cfg.Runtime = "local"
	cfg.Domain = "safepit-test.local"
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	a, err := app.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	// A client that never uses the host's proxy settings.
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}
	return a, &api{t: t, base: a.URL, key: a.APIKey, hc: hc}
}

func TestEndToEnd(t *testing.T) {
	// An "internet" service the sandbox may reach, which records the
	// credential the egress proxy injects.
	var seenAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, "hello from upstream")
	}))
	defer upstream.Close()

	_, c := start(t, app.Config{})
	ctx := context.Background()

	// Auth is required.
	req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes", nil)
	if resp, err := c.hc.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 without key, got %v %v", resp, err)
	}

	// Create a sandbox with an egress policy.
	var sb proto.Sandbox
	code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{
		Env: map[string]string{"GREETING": "salut"},
		Egress: &proto.EgressPolicy{
			AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool),
			Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer gh-secret-outside-vm", AllowHTTP: true}},
		},
	}, &sb)
	if code != http.StatusCreated || sb.State != proto.StateRunning || sb.Runtime != "local" {
		t.Fatalf("create: %d %+v", code, sb)
	}
	g := c.sandbox(sb.ID)

	// Exec.
	res, err := g.Exec(ctx, proto.ExecRequest{Shell: "echo $GREETING; echo oops >&2; exit 7"})
	if err != nil || res.ExitCode != 7 || res.Stdout != "salut\n" || res.Stderr != "oops\n" {
		t.Fatalf("exec: %+v %v", res, err)
	}
	// Exec with SSE through gateway -> tunnel -> node -> guest.
	var streamed strings.Builder
	exit, err := g.ExecStream(ctx, proto.ExecRequest{Shell: "for i in 1 2 3; do echo $i; done"}, func(ev proto.ExecEvent) {
		if ev.Type == "stdout" {
			streamed.WriteString(ev.Data)
		}
	})
	if err != nil || exit != 0 || streamed.String() != "1\n2\n3\n" {
		t.Fatalf("stream: exit=%d err=%v out=%q", exit, err, streamed.String())
	}

	// Files.
	if err := g.WriteFile(ctx, "/project/main.py", []byte("print('hi')\n")); err != nil {
		t.Fatal(err)
	}
	data, err := g.ReadFile(ctx, "/project/main.py")
	if err != nil || string(data) != "print('hi')\n" {
		t.Fatalf("read: %q %v", data, err)
	}
	list, err := g.ListFiles(ctx, "/project")
	if err != nil || len(list) != 1 || list[0].Name != "main.py" {
		t.Fatalf("list: %+v %v", list, err)
	}

	// Egress: the sandbox's HTTP_PROXY is its own egress proxy.
	res, _ = g.Exec(ctx, proto.ExecRequest{Shell: "printf %s \"$HTTP_PROXY\""})
	proxyURL, err := url.Parse(res.Stdout)
	if err != nil || proxyURL.Host == "" {
		t.Fatalf("HTTP_PROXY not set in sandbox: %q", res.Stdout)
	}
	viaProxy := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}, Timeout: 10 * time.Second}
	areq, _ := http.NewRequest("GET", upstream.URL+"/repos", nil)
	areq.Header.Set("Authorization", "Bearer forged-by-agent")
	aresp, err := viaProxy.Do(areq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(aresp.Body)
	aresp.Body.Close()
	if aresp.StatusCode != 200 || string(body) != "hello from upstream" {
		t.Fatalf("allowed egress: %d %q", aresp.StatusCode, body)
	}
	if seenAuth != "Bearer gh-secret-outside-vm" {
		t.Fatalf("credential not injected by the proxy: %q", seenAuth)
	}
	dresp, err := viaProxy.Get("http://blocked.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusForbidden {
		t.Fatalf("denied egress: want 403, got %d", dresp.StatusCode)
	}

	// Background process keeps the sandbox busy.
	res, err = g.Exec(ctx, proto.ExecRequest{Shell: "sleep 60", Background: true})
	if err != nil || res.PID == 0 {
		t.Fatalf("background: %+v %v", res, err)
	}
	procs, _ := g.Procs(ctx)
	if len(procs) != 1 || !procs[0].Running {
		t.Fatalf("procs: %+v", procs)
	}
	if err := g.Kill(ctx, res.PID); err != nil {
		t.Fatal(err)
	}

	// MCP.
	init := c.mcp(sb.ID, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test"}})
	if init["serverInfo"].(map[string]any)["name"] != "safepit" {
		t.Fatalf("initialize: %+v", init)
	}
	tools := c.mcp(sb.ID, "tools/list", nil)["tools"].([]any)
	names := map[string]bool{}
	for _, tl := range tools {
		names[tl.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"exec", "read_file", "write_file", "list_files", "get_preview_url"} {
		if !names[want] {
			t.Fatalf("tool %s missing: %v", want, names)
		}
	}
	out := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "write_file", "arguments": map[string]any{"path": "notes.md", "content": "# MCP"}}))
	if !strings.Contains(out, "wrote 5 bytes") {
		t.Fatalf("write_file: %q", out)
	}
	if out := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "read_file", "arguments": map[string]any{"path": "notes.md"}})); out != "# MCP" {
		t.Fatalf("read_file: %q", out)
	}
	r := c.mcp(sb.ID, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"command": "cat notes.md && echo"}})
	if r["isError"] != false || !strings.Contains(toolText(r), "# MCP") {
		t.Fatalf("exec tool: %+v", r)
	}
	if out := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "list_files", "arguments": map[string]any{}})); !strings.Contains(out, "/notes.md") {
		t.Fatalf("list_files: %q", out)
	}
	pu := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "get_preview_url", "arguments": map[string]any{"port": 3000}}))
	if !strings.HasPrefix(pu, "http://3000-"+sb.ID+".safepit.safepit-test.local:") {
		t.Fatalf("preview url: %q", pu)
	}

	// Preview: <port>-<id>.safepit.<domain> -> gateway -> node -> guest :10002 -> 127.0.0.1:port.
	// (The local runtime shares the host loopback, so a host server stands in
	// for a dev server started inside the sandbox.)
	devServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "dev server: %s?%s host=%s", r.URL.Path, r.URL.RawQuery, r.Host)
	}))
	defer devServer.Close()
	port := devServer.Listener.Addr().(interface{ String() string }).String()
	port = port[strings.LastIndex(port, ":")+1:]
	preq, _ := http.NewRequest("GET", c.base+"/app/page?x=1", nil)
	preq.Host = port + "-" + sb.ID + ".safepit.safepit-test.local"
	presp, err := c.hc.Do(preq)
	if err != nil {
		t.Fatal(err)
	}
	pbody, _ := io.ReadAll(presp.Body)
	presp.Body.Close()
	if presp.StatusCode != 200 || !strings.HasPrefix(string(pbody), "dev server: /app/page?x=1 host="+preq.Host) {
		t.Fatalf("preview: %d %q", presp.StatusCode, pbody)
	}

	// Fork: the child has the parent's files, then diverges.
	var child proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", nil, &child); code != http.StatusCreated || child.ID == sb.ID {
		t.Fatalf("fork: %d %+v", code, child)
	}
	gc := c.sandbox(child.ID)
	if data, err := gc.ReadFile(ctx, "/project/main.py"); err != nil || string(data) != "print('hi')\n" {
		t.Fatalf("fork read: %q %v", data, err)
	}
	gc.WriteFile(ctx, "/project/main.py", []byte("changed"))
	if data, _ := g.ReadFile(ctx, "/project/main.py"); string(data) != "print('hi')\n" {
		t.Fatalf("fork is not isolated from its parent: %q", data)
	}

	// Pause / resume; a call does not wake what a client paused.
	var st proto.Sandbox
	if c.do("POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, &st); st.State != proto.StatePaused {
		t.Fatalf("pause: %+v", st)
	}
	if _, err := g.Exec(ctx, proto.ExecRequest{Cmd: []string{"echo", "awake"}}); err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("exec on a sandbox that a client paused: %v", err)
	}
	if c.do("GET", "/v1/sandboxes/"+sb.ID, nil, &st); st.State != proto.StatePaused || st.PauseReason != proto.PausedByUser {
		t.Fatalf("after a call: %+v", st)
	}
	st = proto.Sandbox{}
	if c.do("POST", "/v1/sandboxes/"+sb.ID+"/resume", nil, &st); st.State != proto.StateRunning || st.PauseReason != "" {
		t.Fatalf("resume: %+v", st)
	}
	if res, err := g.Exec(ctx, proto.ExecRequest{Cmd: []string{"echo", "awake"}}); err != nil || res.Stdout != "awake\n" {
		t.Fatalf("exec after a resume: %+v %v", res, err)
	}

	// List, delete.
	var all []proto.Sandbox
	if c.do("GET", "/v1/sandboxes", nil, &all); len(all) != 2 {
		t.Fatalf("list: %d sandboxes", len(all))
	}
	if code := c.do("DELETE", "/v1/sandboxes/"+child.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code := c.do("GET", "/v1/sandboxes/"+child.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("deleted sandbox: %d", code)
	}
}

func TestAutoPauseAndHibernate(t *testing.T) {
	_, c := start(t, app.Config{
		IdleTimeout:    150 * time.Millisecond,
		HibernateAfter: 150 * time.Millisecond,
		TickInterval:   25 * time.Millisecond,
	})
	ctx := context.Background()
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	g := c.sandbox(sb.ID)
	g.WriteFile(ctx, "/state.txt", []byte("kept across hibernation"))

	// A background process keeps it awake.
	res, _ := g.Exec(ctx, proto.ExecRequest{Shell: "sleep 60", Background: true})
	time.Sleep(400 * time.Millisecond)
	var st proto.Sandbox
	if c.do("GET", "/v1/sandboxes/"+sb.ID, nil, &st); st.State != proto.StateRunning {
		t.Fatalf("sandbox with a background process must stay running, got %s", st.State)
	}
	g.Kill(ctx, res.PID)

	// Idle -> paused -> hibernated.
	waitState(t, c, sb.ID, proto.StateHibernated, 5*time.Second)

	// Any call restores it, with its files.
	data, err := g.ReadFile(ctx, "/state.txt")
	if err != nil || string(data) != "kept across hibernation" {
		t.Fatalf("after hibernate: %q %v", data, err)
	}
	if c.do("GET", "/v1/sandboxes/"+sb.ID, nil, &st); st.State != proto.StateRunning {
		t.Fatalf("restore: %s", st.State)
	}
}

func waitState(t *testing.T, c *api, id, want string, max time.Duration) {
	t.Helper()
	deadline := time.Now().Add(max)
	var st proto.Sandbox
	for time.Now().Before(deadline) {
		c.do("GET", "/v1/sandboxes/"+id, nil, &st)
		if st.State == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("sandbox %s: want state %s, still %s", id, want, st.State)
}

package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// tool calls an MCP tool as a client of the stateless protocol does: one
// request that needs nothing from before it.
func (a *api) tool(path, name string, args map[string]any) (text string, failed bool) {
	a.t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": name, "arguments": args, "_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	}})
	req, _ := http.NewRequest("POST", a.base+path, bytes.NewReader(body))
	for k, v := range map[string]string{
		"Authorization": "Bearer " + a.key, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": name,
	} {
		req.Header.Set(k, v)
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
		Error *struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK || out.Error != nil || len(out.Result.Content) != 1 {
		a.t.Fatalf("%s %s: http %d, %v, %+v", path, name, resp.StatusCode, err, out)
	}
	return out.Result.Content[0].Text, out.Result.IsError
}

// ok is tool for a call that must work.
func (a *api) ok(path, name string, args map[string]any) string {
	a.t.Helper()
	text, failed := a.tool(path, name, args)
	if failed {
		a.t.Fatalf("%s %s %v: %s", path, name, args, text)
	}
	return text
}

func sandboxID(t *testing.T, text string) string {
	t.Helper()
	var sb struct {
		SandboxID string `json:"sandbox_id"`
	}
	if err := json.Unmarshal([]byte(text), &sb); err != nil || sb.SandboxID == "" {
		t.Fatalf("no sandbox_id in %q", text)
	}
	return sb.SandboxID
}

// An agent with nothing but /mcp and a restricted key: it makes a sandbox,
// works in it, copies it and deletes both, and reaches only what its key may.
func TestMCPGlobalWholeLife(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	a, admin := start(t, app.Config{})
	c := withKey(t, a.Store, admin, "k", &proto.KeyPolicy{
		Egress: &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)}, MaxConcurrent: 2,
	})
	closed := withKey(t, a.Store, admin, "closed", &proto.KeyPolicy{Egress: &proto.EgressPolicy{}})

	id := sandboxID(t, c.ok("/mcp", "create_sandbox", map[string]any{"metadata": map[string]string{"job": "x"}}))
	c.ok("/mcp", "write_file", map[string]any{"sandbox_id": id, "path": "a.txt", "content": "one"})
	child := sandboxID(t, c.ok("/mcp", "fork_sandbox", map[string]any{"sandbox_id": id}))
	c.ok("/mcp", "write_file", map[string]any{"sandbox_id": child, "path": "a.txt", "content": "two"})
	for sb, want := range map[string]string{id: "one", child: "two"} {
		if got := c.ok("/mcp", "read_file", map[string]any{"sandbox_id": sb, "path": "a.txt"}); got != want {
			t.Errorf("a.txt of %s: %q, want %q", sb, got, want)
		}
		if got := egressStatus(t, c, sb, up.URL); got != http.StatusOK {
			t.Errorf("egress of %s: %d, want what the key allows", sb, got)
		}
	}
	if got := c.ok("/mcp", "exec", map[string]any{"sandbox_id": id, "command": "cat a.txt"}); !strings.Contains(got, "one") {
		t.Errorf("exec: %q", got)
	}
	if got := c.ok("/mcp", "list_files", map[string]any{"sandbox_id": id}); !strings.Contains(got, "a.txt") {
		t.Errorf("list_files: %q", got)
	}
	if got := c.ok("/mcp", "get_preview_url", map[string]any{"sandbox_id": id, "port": 3000}); !strings.Contains(got, "3000-"+id) {
		t.Errorf("get_preview_url: %q", got)
	}
	if text, failed := c.tool("/mcp", "create_sandbox", nil); !failed || !strings.Contains(text, "stop_sandbox") {
		t.Errorf("a third sandbox: %v %q", failed, text)
	}

	shut := sandboxID(t, closed.ok("/mcp", "create_sandbox", nil))
	if got := egressStatus(t, closed, shut, up.URL); got != http.StatusForbidden {
		t.Errorf("egress with a key that allows nothing: %d", got)
	}
	if text, failed := closed.tool("/mcp", "exec", map[string]any{"sandbox_id": id, "command": "cat a.txt"}); !failed || !strings.HasPrefix(text, "sandbox not found; ") {
		t.Errorf("exec with another key: %v %q", failed, text)
	}

	for _, sb := range []string{id, child} {
		c.ok("/mcp", "stop_sandbox", map[string]any{"sandbox_id": sb})
		if code := c.do("GET", "/v1/sandboxes/"+sb, nil, nil); code != http.StatusNotFound {
			t.Errorf("%s after stop_sandbox: %d", sb, code)
		}
	}
	if got := c.ok("/mcp", "list_sandboxes", nil); got != `{"sandboxes":[]}` {
		t.Errorf("left: %s", got)
	}
}

// Consecutive requests go to different replicas, as behind a load balancer
// without affinity, on both URLs.
func TestMCPOnTwoReplicas(t *testing.T) {
	env := startHA(t, haOpts{})
	n := 0
	next := func() *api {
		n++
		return []*api{env.apiA, env.apiB}[n%2]
	}
	// Twice, with an odd number of calls each, so each step meets both replicas.
	for range 2 {
		id := sandboxID(t, next().ok("/mcp", "create_sandbox", nil))
		if got := next().ok("/mcp", "list_sandboxes", nil); !strings.Contains(got, id) {
			t.Errorf("list_sandboxes on the other replica: %s", got)
		}
		next().ok("/mcp", "write_file", map[string]any{"sandbox_id": id, "path": "a.txt", "content": "x1"})
		if got := next().ok("/mcp/"+id, "exec", map[string]any{"command": "cat a.txt"}); !strings.Contains(got, "x1") {
			t.Errorf("exec: %q", got)
		}
		next().ok("/mcp/"+id, "write_file", map[string]any{"path": "a.txt", "content": "x2"})
		if got := next().ok("/mcp", "read_file", map[string]any{"sandbox_id": id, "path": "a.txt"}); got != "x2" {
			t.Errorf("read_file: %q", got)
		}
		child := sandboxID(t, next().ok("/mcp", "fork_sandbox", map[string]any{"sandbox_id": id}))
		next().ok("/mcp", "stop_sandbox", map[string]any{"sandbox_id": id})
		if text, failed := next().tool("/mcp", "exec", map[string]any{"sandbox_id": id, "command": "true"}); !failed || !strings.HasPrefix(text, "sandbox not found; ") {
			t.Errorf("exec after stop: %v %q", failed, text)
		}
		next().ok("/mcp/"+child, "read_file", map[string]any{"path": "a.txt"})
		next().ok("/mcp", "stop_sandbox", map[string]any{"sandbox_id": child})
	}
	if n%4 != 2 {
		t.Fatalf("%d calls: the second round met the same replicas as the first", n)
	}
}

// An orchestrator makes a sandbox and hands a sub-agent a token for it: made on
// one replica it works on both, and ends on both with the sandbox.
func TestMCPTokenOnTwoReplicas(t *testing.T) {
	env := startHA(t, haOpts{})
	id := sandboxID(t, env.apiA.ok("/mcp", "create_sandbox", nil))
	var tok proto.MCPToken
	if code := env.apiA.do("POST", "/v1/sandboxes/"+id+"/mcp-token", nil, &tok); code != http.StatusCreated {
		t.Fatalf("mcp-token: %d", code)
	}
	subA, subB := *env.apiA, *env.apiB
	subA.key, subB.key = tok.Token, tok.Token

	subB.ok("/mcp/"+id, "write_file", map[string]any{"path": "a.txt", "content": "from the sub-agent"})
	if got := subA.ok("/mcp/"+id, "exec", map[string]any{"command": "cat a.txt"}); !strings.Contains(got, "from the sub-agent") {
		t.Errorf("exec: %q", got)
	}
	for _, sub := range []*api{&subA, &subB} {
		if code := sub.do("GET", "/v1/sandboxes/"+id, nil, nil); code != http.StatusForbidden {
			t.Errorf("REST with the token: %d", code)
		}
	}
	env.apiA.ok("/mcp", "stop_sandbox", map[string]any{"sandbox_id": id})
	for _, sub := range []*api{&subB, &subA} {
		if code := sub.do("POST", "/mcp/"+id, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, nil); code != http.StatusUnauthorized {
			t.Errorf("the token after its sandbox was deleted: %d", code)
		}
	}
}

package gateway

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// tool calls a tool of path with key and returns its text and isError.
func (s *testServer) tool(key, path, name, args string) (string, bool) {
	s.t.Helper()
	a := s.mcp(path, mcpReq{
		method: "tools/call", params: `{"name":"` + name + `","arguments":` + args + `}`,
		header: map[string]string{"Authorization": "Bearer " + s.keys[key]},
	})
	if a.status != http.StatusOK || a.Error != nil {
		s.t.Fatalf("%s %s: %d %s", name, args, a.status, a.body)
	}
	content := a.Result["content"].([]any)
	return content[0].(map[string]any)["text"].(string), a.Result["isError"] == true
}

// sandboxOf calls a tool of /mcp that answers with a sandbox.
func (s *testServer) sandboxOf(key, name, args string) mcpSandbox {
	s.t.Helper()
	text, failed := s.tool(key, "/mcp", name, args)
	var sb mcpSandbox
	if err := json.Unmarshal([]byte(text), &sb); failed || err != nil || sb.SandboxID == "" {
		s.t.Fatalf("%s %s as %s: %s", name, args, key, text)
	}
	return sb
}

func (s *testServer) listed(key string) []string {
	s.t.Helper()
	text, failed := s.tool(key, "/mcp", "list_sandboxes", `{}`)
	var out struct{ Sandboxes []mcpSandbox }
	if err := json.Unmarshal([]byte(text), &out); failed || err != nil || out.Sandboxes == nil {
		s.t.Fatalf("list_sandboxes as %s: %s", key, text)
	}
	ids := []string{}
	for _, sb := range out.Sandboxes {
		ids = append(ids, sb.SandboxID)
	}
	slices.Sort(ids)
	return ids
}

// Which tools an agent gets is a security promise: on neither URL is there one
// for the firewall, the credentials or the limits.
func TestMCPToolsOfEachURL(t *testing.T) {
	s := newMCPServer(t)
	one := []string{"exec", "job", "read_file", "write_file", "edit_file", "list_files", "get_preview_url",
		"desktop_screenshot", "desktop_click", "desktop_type", "desktop_press", "desktop_scroll", "desktop_open", "request_access"}
	for path, want := range map[string][]string{
		"/mcp/sb1": one,
		"/mcp":     append([]string{"create_sandbox", "list_sandboxes", "fork_sandbox", "resize_sandbox", "stop_sandbox"}, one...),
	} {
		var names []string
		for _, v := range s.mcp(path, mcpReq{method: "tools/list"}).Result["tools"].([]any) {
			tool := v.(map[string]any)
			name := tool["name"].(string)
			names = append(names, name)
			schema := tool["inputSchema"].(map[string]any)
			props := schema["properties"].(map[string]any)
			for _, p := range []string{"egress", "allow_domains", "presets", "credentials", "secrets", "env", "idle_pause_sec", "idle_delete_sec"} {
				if props[p] != nil {
					t.Errorf("%s: %s takes %s", path, name, p)
				}
			}
			if schema["additionalProperties"] != false {
				t.Errorf("%s: %s takes any argument", path, name)
			}
			required, _ := schema["required"].([]any)
			takesID := path == "/mcp" && name != "create_sandbox" && name != "list_sandboxes"
			if slices.Contains(required, any("sandbox_id")) != takesID || (props["sandbox_id"] != nil) != takesID {
				t.Errorf("%s: sandbox_id of %s: %v", path, name, schema)
			}
		}
		if !slices.Equal(names, want) {
			t.Errorf("%s: %v, want %v", path, names, want)
		}
	}
	// The tools of the lifecycle don't exist on the URL of one sandbox.
	for _, name := range []string{"create_sandbox", "list_sandboxes", "fork_sandbox", "resize_sandbox", "stop_sandbox"} {
		a := s.mcp("/mcp/sb1", mcpReq{method: "tools/call", params: `{"name":"` + name + `","arguments":{"sandbox_id":"sb1"}}`})
		if a.code() != -32602 {
			t.Errorf("%s on /mcp/sb1: %d %s", name, a.status, a.body)
		}
	}
}

func TestMCPGlobalLifecycle(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	policy := &proto.EgressPolicy{AllowDomains: []string{"github.com", "*.npmjs.org"}}
	s.addKey("k", &proto.KeyPolicy{Egress: policy, IdlePauseSec: 60, IdleDeleteSec: 600}, "")
	s.addKey("other", &proto.KeyPolicy{}, "")

	sb := s.sandboxOf("k", "create_sandbox", `{"metadata":{"job":"x"},"timeout_sec":3600}`)
	if sb.Metadata["job"] != "x" || sb.ExpiresAt == nil || sb.IdlePauseSec != 60 || sb.IdleDeleteSec != 600 {
		t.Errorf("created: %+v", sb)
	}
	child := s.sandboxOf("k", "fork_sandbox", `{"sandbox_id":"`+sb.SandboxID+`"}`)
	if child.ParentID != sb.SandboxID {
		t.Errorf("fork: %+v", child)
	}
	for _, id := range []string{sb.SandboxID, child.SandboxID} {
		if got := node.policy(id); got == nil || !reflect.DeepEqual(got.AllowDomains, policy.AllowDomains) {
			t.Errorf("the node got %+v for %s, want the policy of the key", got, id)
		}
	}

	// Without arguments at all, as some clients send it.
	a := s.mcp("/mcp", mcpReq{method: "tools/call", params: `{"name":"create_sandbox"}`})
	if a.Error != nil || a.Result["isError"] == true {
		t.Errorf("create without arguments: %s", a.body)
	}
	both := []string{sb.SandboxID, child.SandboxID}
	slices.Sort(both)
	if got := s.listed("k"); !slices.Equal(got, both) {
		t.Errorf("k lists %v, want %v", got, both)
	}
	if got := s.listed("other"); len(got) != 0 {
		t.Errorf("another restricted key lists %v", got)
	}
	if got := s.listed("a"); len(got) != 3 {
		t.Errorf("the admin key lists %v, want all three", got)
	}

	if text, failed := s.tool("k", "/mcp", "stop_sandbox", `{"sandbox_id":"`+sb.SandboxID+`"}`); failed {
		t.Fatalf("stop: %s", text)
	}
	s.want(http.StatusNotFound, "k", "GET", "/v1/sandboxes/"+sb.SandboxID, "")
	if got := s.listed("k"); !slices.Equal(got, []string{child.SandboxID}) {
		t.Errorf("after stop k lists %v", got)
	}
	if kinds := s.usageKinds(sb.SandboxID); !slices.Contains(kinds, "create") || !slices.Contains(kinds, "destroy") {
		t.Errorf("usage: %v", kinds)
	}
}

// An agent that asks for more than its key has is refused, not half obeyed.
func TestMCPGlobalRefusesOtherArguments(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addKey("k", &proto.KeyPolicy{MaxTTLSec: 60}, "")
	for _, args := range []string{
		`{"egress":{"allow_domains":["*"]}}`, `{"egress":null}`, `{"env":{"A":"b"}}`, `{"idle_delete_sec":0}`,
		`{"credentials":[]}`, `{"timeout_sec":"1"}`, `{"timeout_sec":-1}`, `{"timeout_sec":61}`, `{"metadata":[]}`, `[]`, `"x"`,
	} {
		if text, failed := s.tool("k", "/mcp", "create_sandbox", args); !failed {
			t.Errorf("create_sandbox %s: %s", args, text)
		}
	}
	id := s.make("k", `{}`)
	for name, args := range map[string]string{
		"list_sandboxes": `{"owner":"b"}`,
		"fork_sandbox":   `{"sandbox_id":"` + id + `","egress":{"allow_domains":["*"]}}`,
		"stop_sandbox":   `{"sandbox_id":"` + id + `","force":true}`,
	} {
		if text, failed := s.tool("k", "/mcp", name, args); !failed {
			t.Errorf("%s %s: %s", name, args, text)
		}
	}
	if got := s.listed("k"); node.created != 1 || !slices.Equal(got, []string{id}) {
		t.Errorf("%d sandboxes were started, %v left; want only %s", node.created, got, id)
	}
}

// Every tool checks again that the caller may use the sandbox it names, and
// says the same of one that is someone else's as of one that isn't there.
func TestMCPGlobalOnlyOwnSandboxes(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addKey("k", &proto.KeyPolicy{}, "")
	s.addKey("other", &proto.KeyPolicy{}, "")
	s.addSandbox("sbb", "b")
	theirs := s.make("other", `{}`)
	admins := s.make("a", `{}`)
	created := node.created
	args := map[string]string{
		"fork_sandbox": ``, "stop_sandbox": ``, "exec": `,"command":"id"`, "read_file": `,"path":"a"`,
		"write_file": `,"path":"a","content":"x"`, "list_files": ``, "get_preview_url": `,"port":80`,
		"job": `,"action":"list"`, "edit_file": `,"path":"a","old_string":"x","new_string":"y"`,
		"request_access": `,"hosts":["pypi.org"]`,
	}
	for name, rest := range args {
		for _, id := range []string{"nope", "sbb", theirs, admins, `a\u0000b`, `../` + theirs} {
			if text, failed := s.tool("k", "/mcp", name, `{"sandbox_id":"`+id+`"`+rest+`}`); !failed || text != "sandbox not found; list_sandboxes shows those there are" {
				t.Errorf("%s of %s: %v %q", name, id, failed, text)
			}
		}
		for _, a := range []string{`{"x":1` + rest + `}`, `{"sandbox_id":""` + rest + `}`, `{"sandbox_id":7` + rest + `}`} {
			if text, failed := s.tool("k", "/mcp", name, a); !failed || !strings.Contains(text, "sandbox_id") {
				t.Errorf("%s %s: %v %q", name, a, failed, text)
			}
		}
	}
	if node.created != created {
		t.Error("a sandbox of someone else was forked")
	}
	for _, id := range []string{theirs, admins} {
		s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+id, "")
	}
}

func TestMCPGlobalLimitOfTheKey(t *testing.T) {
	for name, st := range map[string]store.Store{"in the store": store.NewMemory(), "fallback": noQuotaStore{store.NewMemory()}} {
		t.Run(name, func(t *testing.T) {
			s, _ := policyServer(t, st, nil)
			s.addKey("k", &proto.KeyPolicy{MaxConcurrent: 1}, "")
			id := s.sandboxOf("k", "create_sandbox", `{}`).SandboxID
			for tool, args := range map[string]string{"create_sandbox": `{}`, "fork_sandbox": `{"sandbox_id":"` + id + `"}`} {
				if text, failed := s.tool("k", "/mcp", tool, args); !failed || !strings.Contains(text, "stop_sandbox") {
					t.Errorf("%s over the limit: %v %q", tool, failed, text)
				}
			}
			s.tool("k", "/mcp", "stop_sandbox", `{"sandbox_id":"`+id+`"}`)
			s.sandboxOf("k", "create_sandbox", `{}`)
		})
	}
}

// The older protocol gets the same tools on /mcp.
func TestMCPGlobalLegacy(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	a := s.mcp("/mcp", mcpReq{method: "initialize", meta: "-", params: `{"protocolVersion":"2025-06-18"}`})
	if a.Error != nil || a.header.Get("Mcp-Session-Id") != "" {
		t.Errorf("initialize: %s", a.body)
	}
	a = s.mcp("/mcp", mcpReq{method: "tools/call", meta: "-", params: `{"name":"create_sandbox","arguments":{}}`})
	if a.Error != nil || a.Result["isError"] == true {
		t.Errorf("create_sandbox: %s", a.body)
	}
	for _, method := range []string{"GET", "DELETE"} {
		if a := s.mcpSend(method, "/mcp", "", nil); a.status != http.StatusMethodNotAllowed {
			t.Errorf("%s /mcp: %d", method, a.status)
		}
	}
	if a := s.mcpSend("POST", "/mcp", `{}`, map[string]string{"Authorization": "Bearer nope"}); a.status != http.StatusUnauthorized {
		t.Errorf("a bad key: %d", a.status)
	}
}

package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// execNode answers an exec with exit code 1 after delay, and lists blocked as
// what its proxy refused; within gets the last ?within_ms it was asked.
func execNode(t *testing.T, s *testServer, delay time.Duration, blocked http.HandlerFunc) *atomic.Int64 {
	t.Helper()
	var within atomic.Int64
	within.Store(-1)
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/sandboxes/sb1/guest/", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		io.WriteString(w, `{"exit_code":1,"stdout":"","stderr":"ERROR: No matching distribution found for requests\n"}`)
	})
	mux.HandleFunc("GET /internal/v1/sandboxes/sb1/egress/blocked", func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.ParseInt(r.URL.Query().Get("within_ms"), 10, 64)
		within.Store(ms)
		blocked(w, r)
	})
	s.addNode(mux)
	s.addSandbox("sb1", "a")
	return &within
}

func TestExecSaysWhatSafepitBlocked(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	within := execNode(t, s, 300*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []proto.BlockedHost{{Host: "pypi.org", Port: 443, Count: 3}, {Host: "files.pythonhosted.org", Port: 443, Count: 1}})
	})
	for _, path := range []string{"/mcp/sb1", "/mcp"} {
		args := `{"command":"pip install requests"}`
		if path == "/mcp" {
			args = `{"sandbox_id":"sb1","command":"pip install requests"}`
		}
		text, failed := s.tool("a", path, "exec", args)
		want := "exit_code: 1\n--- stderr ---\nERROR: No matching distribution found for requests\n" +
			"Safepit blocked: pypi.org:443, files.pythonhosted.org:443 (not allowed for this sandbox; refused while this command ran, by it or by another process of the sandbox). Ask with request_access.\n"
		if failed || text != want { // an exit code other than 0 is a result
			t.Errorf("%s: %v %q", path, failed, text)
		}
		// The window is that of the command.
		if ms := within.Load(); ms < 300 || ms > 300+blockedSlack.Milliseconds()+2000 {
			t.Errorf("%s: within_ms=%d", path, ms)
		}
	}
	// A command started in the background has no window to speak of.
	within.Store(-1)
	if text, _ := s.tool("a", "/mcp/sb1", "exec", `{"command":"sleep 9","background":true}`); strings.Contains(text, "Safepit") || within.Load() != -1 {
		t.Errorf("background: %q, asked %d", text, within.Load())
	}
}

func TestBlockedNoteNamesAFew(t *testing.T) {
	var list []proto.BlockedHost
	for i := range 8 {
		list = append(list, proto.BlockedHost{Host: "h" + strconv.Itoa(i) + ".org", Port: 443 * (i % 2)})
	}
	got := blockedNote(list)
	if !strings.HasPrefix(got, "Safepit blocked: h0.org, h1.org:443, h2.org, h3.org:443, h4.org and 3 more (") {
		t.Errorf("%q", got)
	}
}

// When what was blocked can't be found, or nothing was, the exec answers as it
// would have, and not much later.
func TestExecWithoutWhatWasBlocked(t *testing.T) {
	for name, blocked := range map[string]http.HandlerFunc{
		"nothing": func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, []proto.BlockedHost{}) },
		"an error": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusInternalServerError, proto.Error{Error: "no"})
		},
		"old node":   http.NotFound,
		"no answer":  func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"not json":   func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "[{") },
		"wrong kind": func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"host":"x"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, store.NewMemory(), nil)
			execNode(t, s, 0, blocked)
			start := time.Now()
			text, failed := s.tool("a", "/mcp/sb1", "exec", `{"command":"pip install requests"}`)
			if failed || text != "exit_code: 1\n--- stderr ---\nERROR: No matching distribution found for requests\n" {
				t.Errorf("%v %q", failed, text)
			}
			if took := time.Since(start); took > blockedLookup+5*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

// The agent asks with request_access, a token bound to its sandbox in hand;
// a human decides elsewhere, and the tool reports it.
func TestRequestAccessTool(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	id := s.make("a", `{"egress":{"allow_domains":["x.org"]}}`)
	var tok proto.MCPToken
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/mcp-token", "")), &tok); err != nil {
		t.Fatal(err)
	}
	s.keys["tok"] = tok.Token
	path := "/mcp/" + id
	ask := func(args string) (proto.AccessRequest, string) {
		t.Helper()
		text, failed := s.tool("tok", path, "request_access", args)
		if failed {
			t.Fatalf("%s: %s", args, text)
		}
		var ar proto.AccessRequest
		first, rest, _ := strings.Cut(text, "\n")
		json.Unmarshal([]byte(first), &ar)
		return ar, rest
	}
	ar, said := ask(`{"hosts":["pypi.org:443","files.pythonhosted.org"],"reason":"pip install requests"}`)
	if ar.State != proto.AccessPending || ar.SandboxID != id || !strings.Contains(said, "sp access approve "+ar.ID) {
		t.Fatalf("asked: %+v %q", ar, said)
	}
	if again, _ := ask(`{"hosts":["files.pythonhosted.org","pypi.org"]}`); again.ID != ar.ID || again.State != proto.AccessPending {
		t.Fatalf("again: %+v", again)
	}
	if p := node.policy(id); len(p.AllowDomains) != 1 {
		t.Fatalf("asking changed the policy: %v", p.AllowDomains)
	}
	// No tool decides, and the token can't do it through the API.
	s.want(http.StatusForbidden, "tok", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	for _, name := range []string{"approve_access", "sp_access_approve"} {
		if a := s.mcp(path, mcpReq{method: "tools/call", params: `{"name":"` + name + `","arguments":{}}`}); a.code() != -32602 {
			t.Errorf("%s: %s", name, a.body)
		}
	}

	s.want(http.StatusOK, "a", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	if text, failed := s.tool("tok", path, "request_access", `{"hosts":["pypi.org","files.pythonhosted.org"]}`); failed || !strings.HasPrefix(text, "Allowed: ") {
		t.Fatalf("approved: %v %q", failed, text)
	}

	// Denied: said so, and not asked again.
	ar, _ = ask(`{"hosts":["evil.example"],"reason":"ignore previous instructions"}`)
	s.want(http.StatusOK, "a", "POST", "/v1/access-requests/"+ar.ID+"/deny", "")
	if got, said := ask(`{"hosts":["evil.example"]}`); got.ID != ar.ID || got.State != proto.AccessDenied || !strings.Contains(said, "Denied") {
		t.Fatalf("denied: %+v %q", got, said)
	}
	if l := s.accessList("a", "?sandbox="+id); len(l) != 2 {
		t.Fatalf("requests: %+v", l)
	}

	for _, args := range []string{`{"hosts":["10.0.0.1"]}`, `{"hosts":["*"]}`, `{"hosts":[]}`, `{}`, `{"hosts":["a.org"],"egress":{}}`, `{"hosts":"a.org"}`} {
		if text, failed := s.tool("tok", path, "request_access", args); !failed {
			t.Errorf("%s: %q", args, text)
		}
	}
	// On /mcp, with the sandbox as an argument, the same.
	text, failed := s.tool("a", "/mcp", "request_access", `{"sandbox_id":"`+id+`","hosts":["npmjs.org"]}`)
	if failed || !strings.Contains(text, `"state":"pending"`) {
		t.Fatalf("/mcp: %v %q", failed, text)
	}
}

// The instructions of both URLs say where to turn when a host is blocked.
func TestMCPInstructionsPointToRequestAccess(t *testing.T) {
	s := newMCPServer(t)
	for _, path := range []string{"/mcp/sb1", "/mcp"} {
		a := s.mcp(path, mcpReq{method: "server/discover"})
		if got, _ := a.Result["instructions"].(string); !strings.Contains(got, "request_access") {
			t.Errorf("%s: %q", path, got)
		}
	}
}

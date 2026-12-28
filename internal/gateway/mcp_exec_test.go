package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// exec always asks the guest to let go of a command in time, and takes the
// answer of one too old to know that: it has waited for the end.
func TestMCPExecWait(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addSandbox("sb1", "a")
	var got map[string]any
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // what the egress policy blocked meanwhile
			writeJSON(w, http.StatusOK, []proto.BlockedHost{})
			return
		}
		b, _ := io.ReadAll(r.Body)
		got = nil
		json.Unmarshal(b, &got)
		writeJSON(w, http.StatusOK, proto.ExecResult{Stdout: "all of it\n"})
	}))
	for args, want := range map[string]any{
		``: 45000.0, `,"wait_ms":null`: 45000.0, `,"wait_ms":7`: 7.0, `,"wait_ms":0`: 1.0, `,"wait_ms":600000`: 50000.0, `,"background":true`: nil,
	} {
		text, failed := s.tool("a", "/mcp/sb1", "exec", `{"command":"x"`+args+`}`)
		if failed || got["wait_ms"] != want {
			t.Errorf("%s: the guest was told %v, want %v; %q", args, got["wait_ms"], want, text)
		}
		if want != nil && text != "exit_code: 0\n--- stdout ---\nall of it\n" {
			t.Errorf("%s: %q", args, text)
		}
	}
	got = nil
	if text, failed := s.tool("a", "/mcp/sb1", "exec", `{"command":"x","wait_ms":-1}`); !failed || got != nil {
		t.Errorf("a negative wait: %q, the guest got %v", text, got)
	}
}

// What a node or a guest refuses is said in the words of the tools.
func TestMCPErrorsSayWhatToDo(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addSandbox("sb1", "a")
	var code int
	var answer proto.Error
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, code, answer) }))
	for _, tc := range []struct {
		code       int
		answer     proto.Error
		tool, args string
		want       string
	}{
		{400, proto.Error{Error: "is a directory; use /v1/files/list"}, "read_file", `{"path":"src"}`, "src: is a directory; use list_files"},
		{404, proto.Error{Error: `"x": no such file or directory`}, "read_file", `{"path":"x"}`, `"x": no such file or directory; list_files shows what is there`},
		{413, proto.Error{Error: "file too large"}, "read_file", `{"path":"x"}`, "x is too large; use exec, for example with head, sed -n or grep"},
		{409, proto.Error{Error: "paused (POST /v1/sandboxes/{id}/resume)", Code: proto.CodeSandboxPaused}, "exec", `{"command":"x"}`, "the sandbox was paused by its owner, and stays paused until they resume it; no tool can do that"},
		{400, proto.Error{Error: `there is no user "x" in the sandbox`}, "exec", `{"command":"x","user":"x"}`, `there is no user "x" in the sandbox`},
	} {
		code, answer = tc.code, tc.answer
		if text, failed := s.tool("a", "/mcp/sb1", tc.tool, tc.args); !failed || text != tc.want {
			t.Errorf("%s %s: %v %q, want %q", tc.tool, tc.args, failed, text, tc.want)
		}
	}
}

func TestMCPUnknownTemplate(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	for _, id := range []string{"zeta", "alpha"} {
		if err := s.cfg.Store.UpsertTemplate(t.Context(), store.Template{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	text, failed := s.tool("a", "/mcp", "create_sandbox", `{"template":"python"}`)
	_, names, ok := strings.Cut(text, `unknown template "python"; there are: `)
	if !failed || !ok || !strings.Contains(names, "alpha, ") || !strings.HasSuffix(names, "zeta") || !strings.Contains(names, " (default)") {
		t.Errorf("%v %q", failed, text)
	}
}

package gateway

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// A long exec starts its answer before it has the result. When that answer is
// cut, the tool says so, and only a node that is really gone is reported as one.
// Nothing runs the command again.
func TestToolWhoseAnswerIsCut(t *testing.T) {
	const (
		cutExec = "lost the connection to the sandbox before the whole answer arrived; the command may have run, in part or in full"
		cutRead = "lost the connection to the sandbox before the whole answer arrived"
	)
	info := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
	}
	alive := info(http.StatusOK, `{"id":"n1"}`)
	const exec, read = `"exec","arguments":{"command":"x"}`, `"read_file","arguments":{"path":"x"}`
	for name, tc := range map[string]struct {
		tool   string
		answer string // what the guest gets to say
		whole  bool
		dies   bool // the node, with the sandbox
		info   http.HandlerFunc
		want   string
		failed bool // the log says that the node failed
	}{
		"after blank lines":         {tool: exec, answer: "\n\n", info: alive, want: cutExec},
		"in the object":             {tool: exec, answer: "\n{\"exit_code\":0,", info: alive, want: cutExec},
		"ended without an object":   {tool: exec, answer: "\n", whole: true, info: alive, want: cutExec},
		"a file":                    {tool: read, answer: "half", info: alive, want: cutRead},
		"an older node":             {tool: exec, answer: "\n", info: info(http.StatusNotFound, ""), want: cutExec},
		"the node is gone":          {tool: exec, answer: "\n", dies: true, info: alive, want: "node unreachable", failed: true},
		"the replica has lost it":   {tool: exec, answer: "\n", info: info(http.StatusBadGateway, `{"error":"node unreachable"}`), want: "node unreachable", failed: true},
		"the result, after a while": {tool: exec, answer: "\n\n{\"exit_code\":0,\"stdout\":\"hi\\n\",\"stderr\":\"\"}\n", whole: true, info: alive, want: "exit_code: 0\n--- stdout ---\nhi\n"},
		"killed for memory":         {tool: exec, answer: `{"exit_code":137,"stdout":"","stderr":"Killed\n","oom_killed":true}`, whole: true, info: alive, want: "exit_code: 137\nkilled: the sandbox ran out of memory; use less, or a sandbox with more memory\n--- stderr ---\nKilled\n"},
	} {
		t.Run(name, func(t *testing.T) {
			log := &syncBuffer{}
			s := newTestServer(t, store.NewMemory(), func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(log, nil)) })
			s.addSandbox("sb1", "a")
			var calls atomic.Int32
			var stop func()
			mux := http.NewServeMux()
			mux.HandleFunc("/internal/v1/info", tc.info)
			mux.HandleFunc("/internal/v1/sandboxes/sb1/guest/", func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				io.WriteString(w, tc.answer)
				http.NewResponseController(w).Flush()
				if tc.dies {
					stop()
				}
				if !tc.whole {
					panic(http.ErrAbortHandler)
				}
			})
			node := s.addNode(mux)
			node.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
			stop = func() { node.Listener.Close() }
			s.nodes.put(s.newNodeConn("n1", "tok", node.URL))

			a := s.mcp("/mcp/sb1", mcpReq{method: "tools/call", params: `{"name":` + tc.tool + `}`})
			content, _ := a.Result["content"].([]any)
			if len(content) != 1 {
				t.Fatalf("answer %d %s", a.status, a.body)
			}
			if got := content[0].(map[string]any)["text"]; got != tc.want {
				t.Errorf("the tool said %q, want %q", got, tc.want)
			}
			if logged := log.take(); strings.Contains(logged, "call to node failed") != tc.failed {
				t.Errorf("logged: %s", logged)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("the guest was called %d times", n)
			}
		})
	}
}

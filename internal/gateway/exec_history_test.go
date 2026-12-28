package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestExecHistoryComesFromTheNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	calls := make(chan string, 1)
	code := 3
	rec := proto.ExecRecord{ID: "ex_1", Shell: "make", State: proto.ExecExited, ExitCode: &code, StartedAt: time.Unix(1, 0).UTC(), DurationMs: 5}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		switch r.URL.Path {
		case "/internal/v1/sandboxes/sb1/history":
			writeJSON(w, http.StatusOK, []proto.ExecRecord{rec})
		case "/internal/v1/sandboxes/sb1/history/ex_1/output":
			writeJSON(w, http.StatusOK, proto.ExecOutput{ExecRecord: rec, Stdout: "a\n"})
		default:
			writeJSON(w, http.StatusNotFound, proto.Error{Error: "the history of the sandbox has no such exec"})
		}
	}))
	s.addSandbox("sb1", "a")
	const path = "/v1/sandboxes/sb1/history"
	const fields = `"id":"ex_1","shell":"make","state":"exited","exit_code":3,"started_at":"1970-01-01T00:00:01Z","duration_ms":5`

	if got := strings.TrimSpace(s.want(http.StatusOK, "a", "GET", path, "")); got != "[{"+fields+"}]" {
		t.Errorf("history: %s", got)
	}
	if got := <-calls; got != "GET /internal/v1/sandboxes/sb1/history" {
		t.Errorf("the node got %s", got)
	}
	if got := strings.TrimSpace(s.want(http.StatusOK, "a", "GET", path+"/ex_1/output", "")); got != "{"+fields+`,"stdout":"a\n","stderr":""}` {
		t.Errorf("output: %s", got)
	}
	<-calls
	s.want(http.StatusNotFound, "a", "GET", path+"/ex_2/output", "")
	<-calls
	for _, id := range []string{"a%2Fb", "..%2F..%2Fpause", "EX", strings.Repeat("a", 33)} {
		s.want(http.StatusBadRequest, "a", "GET", path+"/"+id+"/output", "")
	}
	s.want(http.StatusNotFound, "b", "GET", path, "")
	s.want(http.StatusNotFound, "b", "GET", path+"/ex_1/output", "")
	if len(calls) > 0 {
		t.Errorf("the node got %s", <-calls)
	}
}

func TestExecHistoryOnAnOldNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	if body := s.want(http.StatusConflict, "a", "GET", "/v1/sandboxes/sb1/history", ""); !strings.Contains(body, "upgrade") {
		t.Errorf("answer: %s", body)
	}
}

package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestLogsComeFromTheNode(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	calls := make(chan string, 1)
	status := http.StatusOK
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.String()
		if status != http.StatusOK {
			writeJSON(w, status, proto.Error{Error: "runtime: sandbox not found"})
			return
		}
		writeJSON(w, http.StatusOK, proto.LogPage{Entries: []proto.LogEntry{{Cursor: "3", Source: "exec", Text: "a\n"}}, Cursor: "3"})
	}))
	for _, id := range []string{"sb1", "gone", "lost"} {
		s.addSandbox(id, "a")
	}
	if err := st.DeleteSandbox(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.MarkSandboxLost(t.Context(), "lost", "it ran out of memory"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	// Also of a sandbox that is lost or deleted, but only for its owner.
	for _, id := range []string{"sb1", "gone", "lost"} {
		path := "/v1/sandboxes/" + id + "/logs"
		if got := s.want(http.StatusOK, "a", "GET", path+"?after=2&limit=5&x=y", ""); !strings.Contains(got, `"text":"a\n"`) || !strings.Contains(got, `"cursor":"3","more":false}`) {
			t.Errorf("%s: %s", id, got)
		}
		if got := <-calls; got != "GET /internal/v1/sandboxes/"+id+"/logs?after=2&limit=5" {
			t.Errorf("the node got %s", got)
		}
		s.want(http.StatusNotFound, "b", "GET", path, "")
		s.want(http.StatusNotFound, "b", "DELETE", path, "")
		s.want(http.StatusNoContent, "a", "DELETE", path, "")
		if got := <-calls; got != "DELETE /internal/v1/sandboxes/"+id+"/logs" {
			t.Errorf("the node got %s", got)
		}
		for _, q := range []string{"after=x", "after=-1", "after=", "limit=0", "limit=1001", "limit=x"} {
			s.want(http.StatusBadRequest, "a", "GET", path+"?"+q, "")
		}
	}
	s.want(http.StatusNotFound, "a", "GET", "/v1/sandboxes/never/logs", "")
	if len(calls) > 0 {
		t.Errorf("the node got %s", <-calls)
	}
	status = http.StatusNotFound
	if got := s.want(http.StatusNotFound, "a", "GET", "/v1/sandboxes/gone/logs", ""); !strings.Contains(got, "so are its logs") {
		t.Errorf("after the retention: %s", got)
	}
}

func TestLogsOnAnOldNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	if body := s.want(http.StatusConflict, "a", "GET", "/v1/sandboxes/sb1/logs", ""); !strings.Contains(body, "upgrade") {
		t.Errorf("answer: %s", body)
	}
}

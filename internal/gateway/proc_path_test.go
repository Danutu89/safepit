package gateway

import (
	"net/http"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// {pid} arrives decoded and becomes part of the node's path, so anything but a
// number could name another route of the node, or another owner's sandbox.
func TestKillTakesOnlyAPid(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	var reached []string
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.URL.Path)
		w.Write([]byte("{}"))
	}))
	s.addSandbox("sba", "a")
	for _, pid := range []string{"..%2F..%2F..%2F..%2Fsbvictim%2Fguest%2Fv1%2Fprocs%2F1", "1%2F..%2F2", "%2E%2E", "-1", "+1", "x", "1%00"} {
		rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes/sba/procs/"+pid+"/kill", "")
		if rec.Code != http.StatusBadRequest || len(reached) > 0 {
			t.Errorf("pid %s: status %d, the node was asked for %q", pid, rec.Code, reached)
		}
		reached = nil
	}
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes/sba/procs/12/kill", ""); rec.Code != http.StatusOK ||
		len(reached) != 1 || reached[0] != "/internal/v1/sandboxes/sba/guest/v1/procs/12/kill" {
		t.Errorf("pid 12: status %d, the node was asked for %q", rec.Code, reached)
	}
}

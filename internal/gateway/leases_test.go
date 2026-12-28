package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestLeasesGoToTheNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	calls := make(chan string, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req proto.LeaseRequest
		json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusOK, proto.Lease{ID: "turn.1", SandboxID: "sb1", TTLSec: req.TTLSec, ExpiresAt: time.Unix(1, 0)})
	}))
	s.addSandbox("sb1", "a")
	const path = "/v1/sandboxes/sb1/leases/"

	var l proto.Lease
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "a", "PUT", path+"turn.1", `{"ttl_sec":300}`)), &l); err != nil || l.TTLSec != 300 || l.ID != "turn.1" {
		t.Errorf("lease: %+v (%v)", l, err)
	}
	if got := <-calls; got != "PUT /internal/v1/sandboxes/sb1/leases/turn.1" {
		t.Errorf("the node got %s", got)
	}
	s.want(http.StatusNoContent, "a", "DELETE", path+"turn.1", "")
	if got := <-calls; got != "DELETE /internal/v1/sandboxes/sb1/leases/turn.1" {
		t.Errorf("the node got %s", got)
	}

	for _, body := range []string{"", `{"ttl_sec":29}`, `{"ttl_sec":3601}`, `{"ttl_sec":-1}`, `{"ttl_sec":"300"}`} {
		s.want(http.StatusBadRequest, "a", "PUT", path+"a", body)
	}
	for _, id := range []string{"a%2Fb", "%2e%2e", "a%20b", strings.Repeat("a", 65)} {
		if id != "%2e%2e" { // the router resolves it, encoded or not
			s.want(http.StatusBadRequest, "a", "PUT", path+id, `{"ttl_sec":30}`)
			s.want(http.StatusBadRequest, "a", "DELETE", path+id, "")
		}
	}
	s.want(http.StatusNotFound, "b", "PUT", path+"a", `{"ttl_sec":30}`)
	s.want(http.StatusNotFound, "b", "DELETE", path+"a", "")
	if len(calls) > 0 {
		t.Errorf("the node got %s", <-calls)
	}
}

func TestLeaseOnAnOldNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	if body := s.want(http.StatusConflict, "a", "PUT", "/v1/sandboxes/sb1/leases/a", `{"ttl_sec":30}`); !strings.Contains(body, "upgrade") {
		t.Errorf("answer: %s", body)
	}
}

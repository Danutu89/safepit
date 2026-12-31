package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// noScanStore fails the test when a list of everybody's sandboxes is read.
type noScanStore struct {
	*store.Memory
	t *testing.T
}

func (s noScanStore) ListSandboxes(ctx context.Context, owner string) ([]store.Sandbox, error) {
	if owner == "" {
		s.t.Error("reads the sandboxes of everybody")
	}
	return s.Memory.ListSandboxes(ctx, owner)
}

// What runs for every request and every heartbeat must not read the sandboxes
// of others.
func TestRequestsAndHeartbeatsDoNotReadEverySandbox(t *testing.T) {
	s := newTestServer(t, noScanStore{store.NewMemory(), t}, nil)
	node := http.NewServeMux()
	node.HandleFunc("GET /internal/v1/held", func(w http.ResponseWriter, _ *http.Request) { holds()(w) })
	node.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, proto.NodeSandbox{Runtime: "fake", State: proto.StateRunning})
	})
	s.addNode(node)
	s.addSandbox("sb1", "a")
	for _, path := range []string{"/v1/sandboxes", "/v1/sandboxes/sb1/fork"} {
		if w := s.call(t.Context(), "a", "POST", path, "{}"); w.Code != http.StatusCreated {
			t.Errorf("POST %s: %d %s", path, w.Code, w.Body)
		}
	}
	if err := s.checkHeld(t.Context(), "n1", nil, nil); err != nil {
		t.Error(err)
	}
}

// A lost sandbox takes no room on its node, nor does one of another node.
func TestLostSandboxesTakeNoCapacity(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, proto.NodeSandbox{Runtime: "fake", State: proto.StateRunning})
	}))
	n, err := s.cfg.Store.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.Capacity = 1
	if err := s.cfg.Store.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	s.addSandbox("sb1", "a")
	if w := s.call(t.Context(), "a", "POST", "/v1/sandboxes", "{}"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a create on a full node: %d %s", w.Code, w.Body)
	}
	if ok, err := s.cfg.Store.MarkSandboxLost(t.Context(), "sb1", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if w := s.call(t.Context(), "a", "POST", "/v1/sandboxes", "{}"); w.Code != http.StatusCreated {
		t.Errorf("a create on a node with a lost sandbox: %d %s", w.Code, w.Body)
	}
}

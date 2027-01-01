package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// stuckBeatStore holds the write of a heartbeat, as a disk that holds the
// fsync of the database does.
type stuckBeatStore struct {
	*store.Memory
	entered chan struct{}
	release chan struct{}
}

func (s *stuckBeatStore) UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return s.Memory.UpsertNodeIfNotRevoked(ctx, n, read)
}

// A node whose heartbeat arrived is alive, also while the record of it still
// waits for the disk. On the x86 VM of 1 January 2027 a restore right after a
// snapshot of 26 s got "no node that has the snapshot … is connected with room",
// on one node with room: its heartbeats had stalled on the disk for longer than
// NodeTTL.
func TestNodeWhoseHeartbeatWaitsForTheDiskTakesSandboxes(t *testing.T) {
	st := &stuckBeatStore{Memory: store.NewMemory(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	s := newTestServer(t, st, nil)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/internal/v1/sandboxes" {
			var req proto.NodeCreateRequest
			json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	n, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.LastHeartbeat = time.Now().Add(-NodeTTL - 10*time.Second) // the last one that the disk has
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}

	beat := make(chan int, 1)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/n1/heartbeat", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer node-token-1")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		beat <- w.Code
	}()
	released := false
	release := func() {
		if !released {
			released = true
			close(st.release)
		}
	}
	defer release()
	select {
	case <-st.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the heartbeat never reached the store")
	}
	if w := s.call(t.Context(), "a", http.MethodPost, "/v1/sandboxes", `{"template":"base"}`); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("create while the heartbeat waits for the disk: %d %s", w.Code, w.Body)
	}
	release()
	if code := <-beat; code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("heartbeat: %d", code)
	}

	// A node whose last heartbeat is that old, and none arrived since, is gone.
	s2 := newTestServer(t, store.NewMemory(), nil)
	s2.addNode(http.NotFoundHandler())
	n, _ = s2.cfg.Store.GetNode(t.Context(), "n1")
	n.LastHeartbeat = time.Now().Add(-NodeTTL - 10*time.Second)
	if err := s2.cfg.Store.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if w := s2.call(t.Context(), "a", http.MethodPost, "/v1/sandboxes", `{"template":"base"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("create on a node without a heartbeat: %d %s, want 503", w.Code, w.Body)
	}
}

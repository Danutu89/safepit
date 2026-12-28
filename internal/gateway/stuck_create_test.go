package gateway

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A gateway that dies between writing a "creating" record and the node's
// answer leaves nobody to finish it. The reaper removes the record, and the VM
// if there is one, once no replica can still be working on it.
func TestReaperTakesOverStuckCreates(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, func(c *Config) { c.MaxSandboxesPerOwner = 3 })
	var mu sync.Mutex
	var asked []string
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			asked = append(asked, r.URL.RequestURI())
			mu.Unlock()
		}
		if strings.HasSuffix(r.URL.Path, "/sbnovm") {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{State: proto.StateRunning})
	}))
	add := func(sb store.Sandbox) {
		sb.OwnerID, sb.TemplateID, sb.NodeID, sb.Runtime = "a", "base", "n1", "local"
		if err := st.CreateSandbox(t.Context(), sb); err != nil {
			t.Fatal(err)
		}
	}
	add(store.Sandbox{ID: "sbvm", State: proto.StateCreating, ParentID: "sbrun"}) // the VM started
	add(store.Sandbox{ID: "sbnovm", State: proto.StateCreating})                  // it did not
	add(store.Sandbox{ID: "sbrun", State: proto.StateRunning})
	start := time.Now()

	// Another replica may still be creating them.
	s.reapExpired(start.Add(createTimeout))
	if list, _ := st.ListSandboxes(t.Context(), "a"); len(list) != 3 {
		t.Fatalf("%d records left, want 3: a create was reaped while it could still finish", len(list))
	}
	if err := s.checkQuota(t.Context(), store.Sandbox{OwnerID: "a"}, 1, store.Quota{Owner: s.cfg.MaxSandboxesPerOwner}); err == nil {
		t.Fatal("quota not held by the creates under way")
	}

	s.reapExpired(start.Add(createTimeout + createGrace + time.Minute))
	for _, id := range []string{"sbvm", "sbnovm"} {
		if _, err := st.GetSandbox(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s still recorded: %v", id, err)
		}
	}
	if _, err := st.GetSandbox(t.Context(), "sbrun"); err != nil {
		t.Errorf("running sandbox: %v", err)
	}
	if err := s.checkQuota(t.Context(), store.Sandbox{OwnerID: "a"}, 1, store.Quota{Owner: s.cfg.MaxSandboxesPerOwner}); err != nil {
		t.Errorf("quota still held: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	got := strings.Join(asked, " ")
	for _, want := range []string{"/internal/v1/sandboxes/sbvm", "/internal/v1/snapshots?prefix=sandboxes%2Fsbvm%2Ffork%2F"} {
		if !strings.Contains(got+" ", want+" ") {
			t.Errorf("node was not asked for DELETE %s (got %s)", want, got)
		}
	}
	if strings.Contains(got, "sbrun") {
		t.Errorf("running sandbox touched: %s", got)
	}
}

// The reaper's bound holds only because no create or fork outlives
// createTimeout, on any replica.
func TestCreateAndForkAreBounded(t *testing.T) {
	old := createTimeout
	createTimeout = 50 * time.Millisecond
	t.Cleanup(func() { createTimeout = old })
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			writeJSON(w, http.StatusOK, proto.NodeSandbox{State: proto.StateRunning})
		}
	}))
	s.addSandbox("sb1", "a")
	for _, path := range []string{"/v1/sandboxes", "/v1/sandboxes/sb1/fork"} {
		if w := s.call(t.Context(), "a", "POST", path, `{}`); w.Code != http.StatusBadGateway {
			t.Errorf("%s: %d %s, want 502", path, w.Code, w.Body)
		}
	}
	if list, _ := st.ListSandboxes(t.Context(), "a"); len(list) != 1 {
		t.Errorf("%d records left, want only sb1", len(list))
	}
}

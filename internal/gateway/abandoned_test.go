package gateway

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A client that disconnects while its sandbox is being created must not leave
// a record stuck in "creating" (it would hold the owner's quota for ever) nor
// a sandbox running on the node that nobody knows about.
func TestAbandonedCreateLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		live       int // records alive before the call
	}{
		{"create", "/v1/sandboxes", 0},
		{"fork", "/v1/sandboxes/sbparent/fork", 1},
	} {
		for _, dropConn := range []bool{false, true} {
			name := tc.name + "/client gone"
			if dropConn {
				name = tc.name + "/node connection lost"
			}
			t.Run(name, func(t *testing.T) {
				st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				s := newTestServer(t, st, func(c *Config) { c.MaxSandboxesPerOwner = tc.live + 1 })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var mu sync.Mutex
				onNode := map[string]bool{}
				s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.Copy(io.Discard, r.Body) // so the server notices a lost connection
					mu.Lock()
					defer mu.Unlock()
					id := strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes/")
					switch {
					case r.Method == http.MethodPost:
						// The node finishes the work, the answer gets lost.
						list, _ := st.ListSandboxes(context.Background(), "a")
						for _, sb := range list {
							if sb.State == proto.StateCreating {
								onNode[sb.ID] = true
							}
						}
						if !dropConn {
							cancel()
							<-r.Context().Done()
						}
						panic(http.ErrAbortHandler)
					case r.Method == http.MethodDelete && onNode[id]:
						delete(onNode, id)
						w.WriteHeader(http.StatusNoContent)
					case r.Method == http.MethodGet && onNode[id]:
						writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning})
					default:
						s.writeErr(w, r, store.ErrNotFound)
					}
				}))
				if tc.live > 0 {
					s.addSandbox("sbparent", "a")
				}
				if rec := s.call(ctx, "a", "POST", tc.path, "{}"); rec.Code < 500 {
					t.Fatalf("got %d %s", rec.Code, rec.Body)
				}
				list, err := st.ListSandboxes(t.Context(), "a")
				if err != nil || len(list) != tc.live {
					t.Errorf("records left: %+v %v", list, err)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(onNode) != 0 {
					t.Errorf("sandboxes left on the node: %v", onNode)
				}
			})
		}
	}
}

// If the node cannot be asked to clean up either, the record stays, expired,
// so the reaper removes both once the node answers again.
func TestAbandonedCreateIsReapedLater(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	var mu sync.Mutex
	broken, deleted := true, false
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if broken {
			panic(http.ErrAbortHandler)
		}
		deleted = deleted || r.Method == http.MethodDelete
		w.WriteHeader(http.StatusNoContent)
	}))
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", "{}"); rec.Code < 500 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	list, _ := st.ListSandboxes(t.Context(), "a")
	if len(list) != 1 || list[0].State != proto.StateError || list[0].ExpiresAt == nil {
		t.Fatalf("want one expired record in state error, got %+v", list)
	}
	mu.Lock()
	broken = false
	mu.Unlock()
	s.reapExpired(list[0].ExpiresAt.Add(1))
	if list, _ = st.ListSandboxes(t.Context(), "a"); len(list) != 0 || !deleted {
		t.Fatalf("not reaped: %+v, node asked: %v", list, deleted)
	}
}

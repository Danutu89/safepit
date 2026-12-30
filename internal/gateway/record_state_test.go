package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// updateFails refuses the next left calls of RecordSandbox. With lost they are
// done all the same: only the answer is missing.
type updateFails struct {
	*store.Memory
	left atomic.Int32
	lost bool
}

func (f *updateFails) RecordSandbox(ctx context.Context, sb store.Sandbox, use store.UsageEvent, evs ...store.Event) error {
	if f.left.Add(-1) >= 0 {
		if f.lost {
			f.Memory.RecordSandbox(ctx, sb, use, evs...)
		}
		return errDBDown
	}
	return f.Memory.RecordSandbox(ctx, sb, use, evs...)
}

// vmNode is a node that only remembers which sandboxes it runs. onStart, if
// set, is called before the VM runs, while the gateway waits for the answer.
type vmNode struct {
	mu      sync.Mutex
	vms     map[string]bool
	onStart func(id string)
}

func (n *vmNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes/")
	switch r.Method {
	case http.MethodPost:
		var req struct {
			ID    string `json:"id"`
			NewID string `json:"new_id"`
		}
		if err := decodeLenient(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.NewID != "" {
			req.ID = req.NewID
		}
		if n.onStart != nil {
			n.onStart(req.ID)
		}
		n.set(req.ID, true)
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
	case http.MethodDelete:
		n.set(id, false)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning})
	}
}

func (n *vmNode) set(id string, on bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if on {
		n.vms[id] = true
	} else {
		delete(n.vms, id)
	}
}

func (n *vmNode) running() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.vms)
}

// A create or fork whose final state cannot be stored must not be answered
// 201: the record would stay "creating", and the reaper would later destroy a
// sandbox the client believes it owns.
func TestCreateIsNotConfirmedBeforeItsStateIsStored(t *testing.T) {
	for _, op := range []struct{ name, path, body string }{
		{"create", "/v1/sandboxes", `{"template":"base"}`},
		{"fork", "/v1/sandboxes/src/fork", ""},
	} {
		t.Run(op.name, func(t *testing.T) {
			st := &updateFails{Memory: store.NewMemory()}
			s := newTestServer(t, st, nil)
			node := &vmNode{vms: map[string]bool{}}
			s.addNode(node)
			if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
				t.Fatal(err)
			}
			s.addSandbox("src", "a")
			others := func() (out []store.Sandbox) {
				list, err := st.ListSandboxes(t.Context(), "a")
				if err != nil {
					t.Fatal(err)
				}
				for _, sb := range list {
					if sb.ID != "src" {
						out = append(out, sb)
					}
				}
				return out
			}

			// One hiccup: the answer is 201 and the record says so.
			st.left.Store(1)
			if rec := s.call(t.Context(), "a", "POST", op.path, op.body); rec.Code != http.StatusCreated {
				t.Fatalf("one failed write: %d %s, want 201", rec.Code, rec.Body)
			}
			if got := others(); len(got) != 1 || got[0].State != proto.StateRunning {
				t.Errorf("one failed write: record %+v, want one running", got)
			}

			// The state cannot be stored at all: no 201, no VM, no record.
			st.left.Store(1000)
			rec := s.call(t.Context(), "a", "POST", op.path, op.body)
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("writes failing: %d %s, want 500", rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), "10.0.0.7") {
				t.Errorf("the answer shows the store's error: %s", rec.Body)
			}
			if n := node.running(); n != 1 {
				t.Errorf("%d sandboxes on the node, want 1: the failed one still runs", n)
			}
			if got := others(); len(got) != 1 {
				t.Errorf("%d records, want 1", len(got))
			}
		})
	}
}

// A write that was done although it failed is tried again, and counts once.
func TestACreateIsCountedOnce(t *testing.T) {
	st := &updateFails{Memory: store.NewMemory(), lost: true}
	s := newTestServer(t, st, nil)
	s.addNode(&vmNode{vms: map[string]bool{}})
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	st.left.Store(2)
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"template":"base"}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if l, err := st.ListUsage(t.Context(), ""); err != nil || len(l) != 1 || l[0].Kind != "create" {
		t.Errorf("usage %+v, %v; want one create", l, err)
	}
}

// A sandbox deleted while its node is still starting it has no record left
// once the node is done: nobody would ever stop it.
func TestDeleteDuringCreateLeavesNothingOnTheNode(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	node := &vmNode{vms: map[string]bool{}}
	node.onStart = func(id string) {
		if rec := s.call(context.Background(), "a", "DELETE", "/v1/sandboxes/"+id, ""); rec.Code != http.StatusNoContent {
			t.Errorf("delete during create: %d %s", rec.Code, rec.Body)
		}
		if _, err := st.GetSandbox(context.Background(), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("record after delete: %v", err)
		}
	}
	s.addNode(node)
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"template":"base"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("create: %d %s, want 409", rec.Code, rec.Body)
	}
	if n := node.running(); n != 0 {
		t.Errorf("%d sandboxes run on the node with no record", n)
	}
}

package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// twoNodes is a gateway whose sandboxes are all on n1, which is full, and whose
// second node, n2, has room. The two share their snapshots.
func twoNodes(t *testing.T) (s *testServer, st *badStore, n1, n2 *snapNode, id string) {
	t.Helper()
	st = newBadStore()
	s, n1 = snapServer(t, st)
	id = s.make("a", `{}`)
	n1.set(n1.sharedSnapshot)
	n2 = &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}
	n2.set(n2.sharedSnapshot)
	s.nodes.put(newNodeConn("n2", "tok", serveNode(t, n2)))
	putNode(t, st, store.Node{ID: "n1", Capacity: 1, SnapshotsShared: true})
	putNode(t, st, store.Node{ID: "n2", Capacity: 4, SnapshotsShared: true})
	return s, st, n1, n2, id
}

func putNode(t *testing.T, st store.Store, n store.Node) {
	t.Helper()
	n.Runtime, n.LastHeartbeat = "local", time.Now()
	if n.State == "" {
		n.State = "ready"
	}
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
}

// sharedSnapshot answers for a node that writes a copy to the shared store, and
// starts one from there.
func (n *snapNode) sharedSnapshot(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case strings.HasSuffix(r.URL.Path, "/snapshot"):
		writeJSON(w, http.StatusOK, proto.NodeSnapshotResponse{ManifestPrefix: "sandboxes/x/fork/"})
	case strings.HasSuffix(r.URL.Path, "/sandboxes/restore"):
		var req proto.NodeRestoreRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n.sandboxes[req.ID] = true
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
	default:
		return false
	}
	return true
}

// asked reports whether the node got a call that ends in op.
func (n *snapNode) asked(op string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.ContainsFunc(n.calls, func(c string) bool { return strings.HasSuffix(c, op) })
}

// A fork to another node that fails anywhere leaves no copy: not on record, not
// on a node, and not in the quota. The same fork works later.
func TestForkToAnotherNodeThatFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		wreck func(st *badStore, n1, n2 *snapNode)
	}{
		{"nodes can't be read", 500, func(st *badStore, _, _ *snapNode) { st.breaks("ListNodes", 1) }},
		{"no record", 500, func(st *badStore, _, _ *snapNode) { st.breaks("CreateSandbox", 1) }},
		{"the source refuses", 500, func(_ *badStore, n1, _ *snapNode) { n1.set(fail(500, "no", "/snapshot")) }},
		{"the destination refuses", 500, func(_ *badStore, _, n2 *snapNode) { n2.set(fail(500, "no", "/restore")) }},
		{"state not stored", 500, func(st *badStore, _, _ *snapNode) {
			st.on("UpdateSandbox", func(n int) error {
				if n <= 1+len(recordRetries) {
					return errChaos
				}
				return nil
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, n1, n2, id := twoNodes(t)
			path := "/v1/sandboxes/" + id + "/fork"
			tc.wreck(st, n1, n2)
			s.wantFailure(tc.code, "a", "POST", path, "")
			st.only(t, "after the failure", id)
			if _, n := n2.has(); n != 0 {
				t.Errorf("%d copies run on the other node", n)
			}
			if _, n := n1.has(); n != 1 {
				t.Errorf("the first node has %d sandboxes, want the source", n)
			}

			st.mend()
			n1.set(n1.sharedSnapshot)
			n2.set(n2.sharedSnapshot)
			child := decode[proto.Sandbox](t, s.want(201, "a", "POST", path, ""))
			st.only(t, "after it worked", id, child.ID)
			if _, n := n2.has(); n != 1 {
				t.Errorf("%d copies run on the other node, want 1", n)
			}
		})
	}
}

// A copy that didn't start leaves what was written for it to nobody.
func TestForkThatFailsCleansTheStore(t *testing.T) {
	s, _, n1, n2, id := twoNodes(t)
	n2.set(fail(500, "no", "/restore"))
	s.want(500, "a", "POST", "/v1/sandboxes/"+id+"/fork", "")
	if !n1.asked("DELETE snapshots") {
		t.Errorf("the files of the copy are still there: %v", n1.calls)
	}
}

// Without a shared store, or without room, a fork is refused before any node is
// asked for something.
func TestForkWithNowhereToGo(t *testing.T) {
	for _, tc := range []struct {
		name, why string
		n1, n2    store.Node
	}{
		{"source not shared", "node n1 takes no new sandboxes now", store.Node{Capacity: 1}, store.Node{Capacity: 4, SnapshotsShared: true}},
		{"destination not shared", "destination node n2", store.Node{Capacity: 1, SnapshotsShared: true}, store.Node{Capacity: 4}},
		{"other cpu", "no other node", store.Node{Capacity: 1, SnapshotsShared: true}, store.Node{Capacity: 4, SnapshotsShared: true, CPUTemplate: "T2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, n1, _, id := twoNodes(t)
			tc.n1.ID, tc.n2.ID = "n1", "n2"
			putNode(t, st, tc.n1)
			putNode(t, st, tc.n2)
			if got := s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/fork", ""); !strings.Contains(got, tc.why) {
				t.Errorf("the client is told %s, want %q in it", got, tc.why)
			}
			st.only(t, "refused", id)
			if n1.asked("/snapshot") {
				t.Error("the source was saved for a fork that has nowhere to go")
			}
		})
	}
}

// Several copies: when the nodes can't be read nothing is made.
func TestForksWithoutTheNodes(t *testing.T) {
	for _, method := range []string{"GetNode", "ListNodes"} {
		s, st, _, n2, id := twoNodes(t)
		path, body := "/v1/sandboxes/"+id+"/fork", `{"count":2,"elsewhere":"allow"}`
		st.breaks(method, 1)
		s.wantFailure(503, "a", "POST", path, body)
		st.only(t, method, id)
		if n2.asked("/restore") {
			t.Errorf("%s: a copy was started", method)
		}
		st.mend()
		if l := decode[[]proto.Sandbox](t, s.want(201, "a", "POST", path, body)); len(l) != 2 {
			t.Errorf("%s: %d copies once the store is back", method, len(l))
		}
	}
}

// A node that takes nothing new keeps its sandboxes, and their copies go to
// others when the client doesn't mind.
func TestForksLeaveADrainingNode(t *testing.T) {
	s, st, n1, n2, id := twoNodes(t)
	putNode(t, st, store.Node{ID: "n1", Capacity: 100, SnapshotsShared: true, State: "draining"})
	s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":2,"elsewhere":"allow"}`)
	_, on1 := n1.has()
	_, on2 := n2.has()
	if on1 != 1 || on2 != 2 {
		t.Errorf("%d on the draining node and %d on the other, want 1 and 2", on1, on2)
	}
}

// A node that says it made fewer copies than asked made none that counts.
func TestForksOfANodeThatMiscounts(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	id := s.make("a", `{}`)
	node.set(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/forks") {
			return false
		}
		writeJSON(w, http.StatusOK, []proto.NodeSandbox{{State: proto.StateRunning}})
		return true
	})
	s.want(500, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":2}`)
	st.only(t, "miscounted", id)
}

// When the sandboxes of the nodes can't be counted, a full node doesn't pass for
// an empty one: nothing goes on it.
func TestFullNodeThatCannotBeCounted(t *testing.T) {
	s, st, n1, n2, id := twoNodes(t)
	made1, made2 := len(n1.sandboxes), len(n2.sandboxes)
	st.breaks("CountSandboxesByNode", 1)
	s.wantFailure(503, "a", "POST", "/v1/sandboxes", `{}`)
	s.wantFailure(503, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
	s.wantFailure(503, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":2}`)
	s.wantFailure(503, "a", "POST", "/v1/snapshots/import", importBody)
	st.mend()
	st.only(t, "after the failures", id)
	if len(n1.sandboxes) != made1 || len(n2.sandboxes) != made2 {
		t.Errorf("the nodes have %v and %v", n1.sandboxes, n2.sandboxes)
	}
}

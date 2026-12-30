package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// slowNode is a node whose destroys of the sandboxes that stuck names wait for
// release.
type slowNode struct {
	stuck   func(id string) bool
	held    chan struct{}
	release func()
	mu      sync.Mutex
	asked   map[string]int
	now     int
	most    int
}

func (n *slowNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := path.Base(r.URL.Path)
	idle := id == "expire-idle"
	if idle {
		id = path.Base(path.Dir(r.URL.Path))
	}
	switch {
	case r.Method == http.MethodDelete || idle:
		n.mu.Lock()
		n.asked[id]++
		n.now++
		n.most = max(n.most, n.now)
		n.mu.Unlock()
		if n.stuck(id) {
			<-n.held
		} else {
			time.Sleep(time.Millisecond)
		}
		n.mu.Lock()
		n.now--
		n.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case id == "sandboxes": // all of them, asleep for a day
		var l []proto.NodeSandbox
		for i := range 20 {
			l = append(l, proto.NodeSandbox{ID: fmt.Sprint("idle", i), State: proto.StatePaused, LastActive: time.Now().Add(-24 * time.Hour)})
		}
		writeJSON(w, http.StatusOK, l)
	default:
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning})
	}
}

// reapRig is a gateway with nodes named by their number.
func reapRig(t *testing.T, stuck ...func(string) bool) (*testServer, []*slowNode) {
	s := newTestServer(t, store.NewMemory(), nil)
	var nodes []*slowNode
	for i, f := range stuck {
		n := &slowNode{stuck: f, held: make(chan struct{}), asked: map[string]int{}}
		n.release = sync.OnceFunc(func() { close(n.held) })
		ts := httptest.NewServer(n)
		t.Cleanup(ts.Close)
		t.Cleanup(n.release) // before that, also when the test fails
		id, now := fmt.Sprint("n", i), time.Now().UTC()
		if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: id, URL: ts.URL, Runtime: "local", State: "ready", Capacity: 100,
			TokenHash: store.HashKey("tok"), LastHeartbeat: now, TokenIssuedAt: now, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		s.nodes.put(newNodeConn(id, "tok", ts.URL))
		nodes = append(nodes, n)
	}
	return s, nodes
}

func (s *testServer) expired(node int, ids ...string) {
	s.t.Helper()
	gone := time.Now().Add(-time.Minute)
	for _, id := range ids {
		sb := store.Sandbox{ID: id, OwnerID: "a", TemplateID: "base", NodeID: fmt.Sprint("n", node), Runtime: "local", State: proto.StateRunning, ExpiresAt: &gone}
		if strings.HasPrefix(id, "idle") {
			sb.ExpiresAt, sb.IdleDeleteSec, sb.State = nil, 60, proto.StatePaused
		}
		if err := s.cfg.Store.CreateSandbox(s.t.Context(), sb); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *testServer) left(prefix string) (n int) {
	s.t.Helper()
	l, err := s.cfg.Store.ListSandboxes(s.t.Context(), "")
	if err != nil {
		s.t.Fatal(err)
	}
	for _, sb := range l {
		if strings.HasPrefix(sb.ID, prefix) {
			n++
		}
	}
	return n
}

func numbered(prefix string, n int) (l []string) {
	for i := range n {
		l = append(l, fmt.Sprint(prefix, i))
	}
	return l
}

func always() bool { return true }

// One destroy that hangs keeps one place of its node: neither the other
// sandboxes there nor the other nodes wait for it, whether their time is over
// or they were idle for too long.
func TestReaperBesideAStuckDestroy(t *testing.T) {
	s, nodes := reapRig(t, func(id string) bool { return id == "bad0" }, func(string) bool { return false })
	s.expired(0, "bad0")
	s.expired(0, numbered("here", 20)...)
	s.expired(1, numbered("there", 20)...)
	s.expired(1, numbered("idle", 20)...)
	r := newReaping(always)
	s.reapRound(r, time.Now())
	eventually(t, "all others are gone", func() bool { return s.left("") == 1 })

	// The next rounds go on without that node, and ask it nothing twice.
	s.expired(1, numbered("later", 20)...)
	for range 3 {
		s.reapRound(r, time.Now())
	}
	eventually(t, "those that came later are gone", func() bool { return s.left("later") == 0 })
	nodes[0].release()
	r.wg.Wait()
	if n := s.left(""); n != 0 {
		t.Errorf("%d left", n)
	}
	for i, n := range nodes {
		if n.most > reapPerNode {
			t.Errorf("node %d destroyed %d at once, want at most %d", i, n.most, reapPerNode)
		}
	}
	if n := nodes[0].asked["bad0"]; n != 1 {
		t.Errorf("the one that hangs was asked for %d times", n)
	}
}

// A node on which all destroys hang has its own places, and no more. The files
// of an abandoned snapshot that it doesn't delete hold up no round either.
func TestReaperBesideAStuckNode(t *testing.T) {
	s, nodes := reapRig(t, func(string) bool { return true }, func(string) bool { return false })
	s.expired(0, numbered("bad", 30)...)
	s.expired(1, numbered("good", 30)...)
	if err := s.cfg.Store.CreateSnapshot(t.Context(), store.Snapshot{ID: "snap", OwnerID: "a", Name: "x", NodeID: "n0", State: proto.SnapshotCreating,
		CreatedAt: time.Now().Add(-24 * time.Hour)}, 0); err != nil {
		t.Fatal(err)
	}
	r := newReaping(always)
	for range 3 {
		s.reapRound(r, time.Now())
	}
	eventually(t, "the other node is done", func() bool { return s.left("good") == 0 })
	// In the path of the snapshot's files the last part is always this.
	files := func() int { nodes[0].mu.Lock(); defer nodes[0].mu.Unlock(); return nodes[0].asked["snapshots"] }
	eventually(t, "the files are being deleted", func() bool { return files() == 1 })
	nodes[0].mu.Lock()
	asked := len(nodes[0].asked) - 1
	nodes[0].mu.Unlock()
	if asked > reapPerNode || s.left("bad") != 30 {
		t.Errorf("%d were begun and %d are left", asked, s.left("bad"))
	}
	nodes[0].release()
	r.wg.Wait()
	if n := s.left(""); n != 0 || nodes[0].most > reapPerNode+1 {
		t.Errorf("%d left, %d at once", n, nodes[0].most)
	}
	if l, err := s.cfg.Store.ListSnapshots(t.Context(), ""); err != nil || len(l) != 0 || files() != 1 {
		t.Errorf("snapshots left: %v %v; asked %d times", l, err, files())
	}
}

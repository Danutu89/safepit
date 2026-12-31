package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// sized is a node with that much memory and that many CPUs, all of it for
// sandboxes, the CPUs four times.
func sized(id string, gib, cpus int64, change ...func(*store.Node, *proto.NodeResources)) store.Node {
	n := store.Node{ID: id, State: "ready", Runtime: "local", LastHeartbeat: time.Now(), Features: proto.NodeFeatureResources}
	res := proto.NodeResources{MemoryMiB: gib << 10, CPUs: cpus, DiskMiB: 1 << 20, DiskFreeMiB: 1 << 20, MemoryOvercommit: 1, CPUOvercommit: 4}
	for _, c := range change {
		c(&n, &res)
	}
	n.Resources = storedResources(&res)
	return n
}

// holding is so many sandboxes that take so much together.
func holding(sandboxes int, memoryMiB, vcpus int64) store.NodeLoad {
	return store.NodeLoad{Sandboxes: sandboxes, Taken: proto.Room{MemoryMiB: memoryMiB, VCPUs: vcpus}}
}

func TestPickByWhatIsLeft(t *testing.T) {
	small, big := sized("small", 16, 8), sized("big", 256, 64)
	old := store.Node{ID: "old", State: "ready", Runtime: "local", LastHeartbeat: time.Now()}
	gib := proto.Room{MemoryMiB: 1 << 10, VCPUs: 1}
	starting := func(l store.NodeLoad, n int, room proto.Room) store.NodeLoad {
		l.Starting, l.StartingRoom = n, room
		return l
	}
	for name, c := range map[string]struct {
		nodes []store.Node
		load  map[string]store.NodeLoad
		need  proto.Room
		w     placing
		want  string // "" = no node
	}{
		"the big one has more left though it has more sandboxes": {
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"small": holding(2, 2<<10, 2), "big": holding(20, 20<<10, 20)}, want: "big"},
		"the small one, when the big one is fuller": {
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"small": holding(2, 2<<10, 2), "big": holding(100, 200<<10, 100)}, want: "small"},
		"what a node has least of counts": { // big has most memory left, but no CPUs
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"small": holding(8, 8<<10, 8), "big": holding(100, 10<<10, 250)}, want: "small"},
		"no memory for it on the small one": {
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"big": holding(100, 200<<10, 100)}, need: proto.Room{MemoryMiB: 17 << 10, VCPUs: 1}, want: "big"},
		"no memory anywhere": {
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"small": holding(1, 16<<10, 1), "big": holding(1, 256<<10, 1)}},
		"no CPUs anywhere": {
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"small": holding(1, 1, 32), "big": holding(1, 1, 256)}},
		"--capacity counts as well": {
			nodes: []store.Node{small, sized("big", 256, 64, func(n *store.Node, _ *proto.NodeResources) { n.Capacity = 2 })},
			load:  map[string]store.NodeLoad{"small": holding(10, 10<<10, 10), "big": holding(2, 1<<10, 2)}, want: "small"},
		"a full disk": {
			nodes: []store.Node{small, sized("big", 256, 64, func(_ *store.Node, r *proto.NodeResources) { r.DiskFreeMiB, r.KeepDiskMiB = 5, 10 })}, want: "small"},
		"a busy port": {
			nodes: []store.Node{sized("a", 16, 8, func(_ *store.Node, r *proto.NodeResources) { r.PortMbps = 1000 }), sized("b", 16, 8, func(_ *store.Node, r *proto.NodeResources) { r.PortMbps = 10000 })},
			load:  map[string]store.NodeLoad{"a": {Egress: 100_000_000}, "b": {Egress: 100_000_000}}, want: "b"},
		"a port is never full": {
			nodes: []store.Node{sized("a", 16, 8, func(_ *store.Node, r *proto.NodeResources) { r.PortMbps = 1 })},
			load:  map[string]store.NodeLoad{"a": {Egress: 1 << 40}}, want: "a"},
		"beside a node that doesn't say, the fewest sandboxes": {
			nodes: []store.Node{old, small, big}, load: map[string]store.NodeLoad{"old": holding(1, 1<<30, 1<<20), "small": holding(2, 2, 2), "big": holding(3, 3, 3)}, want: "old"},
		"and still none where there is no room": {
			nodes: []store.Node{old, small}, load: map[string]store.NodeLoad{"old": holding(9, 9, 9), "small": holding(1, 16<<10, 1)}, want: "old"},
		"full only with those that start: it is asked": {
			nodes: []store.Node{small}, load: map[string]store.NodeLoad{"small": starting(holding(16, 16<<10, 16), 1, gib)}, want: "small"},
		"but after one that has room": {
			nodes: []store.Node{small, big}, load: map[string]store.NodeLoad{"small": starting(holding(16, 16<<10, 16), 16, proto.Room{MemoryMiB: 16 << 10, VCPUs: 16}), "big": holding(200, 254<<10, 200)}, want: "big"},
		"and not once it refused": {
			nodes: []store.Node{small}, load: map[string]store.NodeLoad{"small": starting(holding(16, 16<<10, 16), 1, gib)}, w: placing{not: map[string]bool{"small": true}}},
		"full without those that start": {
			nodes: []store.Node{small}, load: map[string]store.NodeLoad{"small": starting(holding(17, 17<<10, 17), 1, gib)}},
	} {
		w := c.w
		w.room = c.need
		if w.room == (proto.Room{}) {
			w.room = gib
		}
		n, err := Pick(c.nodes, w, c.load, nil, time.Now())
		if n.ID != c.want || (c.want == "") != errors.Is(err, ErrNoCapacity) {
			t.Errorf("%s: %q %v, want %q", name, n.ID, err, c.want)
		}
	}
}

// What a node of an owner says is for that owner's sandboxes only, and a full
// one doesn't send them to the nodes that are for all.
func TestPickOnTheNodesOfAnOwner(t *testing.T) {
	nodes := []store.Node{sized("ours", 256, 64), sized("own", 16, 8, func(n *store.Node, _ *proto.NodeResources) { n.OwnerID = "a" })}
	need := proto.Room{MemoryMiB: 1 << 10, VCPUs: 1}
	full := map[string]store.NodeLoad{"own": holding(16, 16<<10, 16)}
	if n, err := Pick(nodes, placing{on: "a", room: need}, nil, nil, time.Now()); err != nil || n.ID != "own" {
		t.Errorf("%q %v", n.ID, err)
	}
	if n, err := Pick(nodes, placing{on: "a", room: need}, full, nil, time.Now()); !errors.Is(err, ErrNoCapacity) {
		t.Errorf("a full node of the owner's: %q %v", n.ID, err)
	}
	if n, err := Pick(nodes, placing{room: need}, map[string]store.NodeLoad{"ours": holding(1, 256<<10, 1)}, nil, time.Now()); !errors.Is(err, ErrNoCapacity) {
		t.Errorf("the nodes for all are full: %q %v", n.ID, err)
	}
}

// What makes no sense is as if the node had said nothing.
func TestStoredResources(t *testing.T) {
	if s := storedResources(nil); s != "" {
		t.Errorf("nothing: %q", s)
	}
	if s := storedResources(&proto.NodeResources{MemoryMiB: -5, MemoryOvercommit: 1}); s != "" {
		t.Errorf("nonsense: %q", s)
	}
	n := sized("n", 16, 8)
	if res, says := n.Has(); !says || res.MemoryMiB != 16<<10 || res.CPUOvercommit != 4 {
		t.Errorf("%+v %v", res, says)
	}
	for _, s := range []string{"", "{", "[]"} {
		if _, says := (store.Node{Resources: s}).Has(); says {
			t.Errorf("%q says something", s)
		}
	}
}

// noRoom answers as a node that is full for these calls.
func noRoom(ops ...string) func(w http.ResponseWriter, r *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !slices.ContainsFunc(ops, func(op string) bool { return strings.HasSuffix(r.Method+" "+r.URL.Path, op) }) {
			return false
		}
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, proto.Error{Error: "no room", Code: proto.CodeNodeFull})
		return true
	}
}

// threeNodes has them in the order in which they are chosen: n1, n2, n3.
func threeNodes(t *testing.T) (*testServer, *badStore, []*snapNode) {
	t.Helper()
	st := newBadStore()
	s := newTestServer(t, st, nil)
	var nodes []*snapNode
	for i := range 3 {
		n := &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}
		id := fmt.Sprint("n", i+1)
		s.nodes.put(newNodeConn(id, "tok", serveNode(t, n)))
		nodes = append(nodes, n)
		rec := sized(id, 256>>i, 64)
		rec.SnapshotsShared = true
		if err := st.UpsertNode(t.Context(), rec); err != nil {
			t.Fatal(err)
		}
	}
	return s, st, nodes
}

func (n *snapNode) count() int { _, c := n.has(); return c }

func TestCreateTriesTheNextNode(t *testing.T) {
	s, st, n := threeNodes(t)
	n[0].set(noRoom("POST /internal/v1/sandboxes"))
	n[1].set(noRoom("POST /internal/v1/sandboxes"))
	id := s.make("a", `{}`)
	if sb, err := st.GetSandbox(t.Context(), id); err != nil || sb.NodeID != "n3" || n[2].count() != 1 || n[0].count()+n[1].count() != 0 {
		t.Errorf("%+v %v", sb, err)
	}
	// None: nothing is left of it, and it may work later.
	n[2].set(noRoom("POST /internal/v1/sandboxes"))
	rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"retryable":true`) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	st.only(t, "after all refused", id)
	for i, n := range n {
		if !n.asked("POST sandboxes") {
			t.Errorf("n%d was not asked", i+1)
		}
	}
	// Any other failure is not for another node: it may have made it.
	n[0].set(fail(500, "no", "POST /internal/v1/sandboxes"))
	n[1].set(nil)
	s.want(500, "a", "POST", "/v1/sandboxes", `{}`)
	if n[1].asked("POST sandboxes") {
		t.Error("another node was asked after a failure")
	}
}

func TestForkTriesTheNextNode(t *testing.T) {
	s, st, n := threeNodes(t)
	id := s.make("a", `{}`) // on n1
	n[0].set(func(w http.ResponseWriter, r *http.Request) bool {
		return noRoom("/fork")(w, r) || n[0].sharedSnapshot(w, r)
	})
	n[1].set(noRoom("/restore"))
	n[2].set(n[2].sharedSnapshot)
	child := decode[proto.Sandbox](t, s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/fork", ""))
	if sb, err := st.GetSandbox(t.Context(), child.ID); err != nil || sb.NodeID != "n3" || n[2].count() != 1 || n[1].count() != 0 {
		t.Errorf("%+v %v", sb, err)
	}
	// Nowhere: neither a record nor its snapshot is left.
	n[2].set(noRoom("/restore"))
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes/"+id+"/fork", ""); rec.Code != http.StatusConflict {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	st.only(t, "after all refused", id, child.ID)
	if !n[0].asked("DELETE snapshots") {
		t.Error("the snapshot for the copy is still there")
	}
}

func TestForksTryTheNextNode(t *testing.T) {
	s, st, n := threeNodes(t)
	id := s.make("a", `{}`)
	n[0].set(func(w http.ResponseWriter, r *http.Request) bool {
		return noRoom("/forks")(w, r) || n[0].sharedSnapshot(w, r)
	})
	n[1].set(noRoom("/restore"))
	n[2].set(n[2].sharedSnapshot)
	s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":3,"elsewhere":"allow"}`)
	all, err := st.ListSandboxes(t.Context(), "a")
	if err != nil || len(all) != 4 {
		t.Fatalf("%d sandboxes, %v", len(all), err)
	}
	for _, sb := range all {
		if sb.ID != id && sb.NodeID != "n3" {
			t.Errorf("a copy is on %s", sb.NodeID)
		}
	}
	if n[2].count() != 3 || n[1].count() != 0 || n[0].count() != 1 {
		t.Errorf("they run %d, %d, %d", n[0].count(), n[1].count(), n[2].count())
	}
}

// The nodes that are for all don't take what an owner's own node has no room for.
func TestFullOwnNode(t *testing.T) {
	s, shared, mine, _ := ownServer(t, store.NewMemory())
	mine.set(noRoom("POST /internal/v1/sandboxes"))
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if shared.asked("POST sandboxes") || !mine.asked("POST sandboxes") {
		t.Error("the wrong node was asked")
	}
	// By the records alone it is the same.
	s.changeNode("mine", func(n *store.Node) {
		n.Resources = storedResources(&proto.NodeResources{MemoryMiB: 100, MemoryOvercommit: 1})
	})
	mine.set(nil)
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if shared.asked("POST sandboxes") || mine.asked("POST sandboxes") {
		t.Error("a node was asked")
	}
	s.want(201, "b", "POST", "/v1/sandboxes", `{}`)
}

// A sandbox in the queue doesn't use up its tries on nodes without room.
func TestQueueWaitsForRoom(t *testing.T) {
	fastRetry(t)
	s, n := queueServer(t, store.NewMemory(), nil)
	s.most("a", 0)
	w := s.queued("a", "")
	tries := 0 // under the lock of n
	n.refuse(func(proto.NodeCreateRequest) int {
		if tries++; tries <= 2*queueTries {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	s.most("a", 1)
	s.becomes("a", w.ID, "running")
}

func (w *moveWorld) asleepWithoutRoom(id string) (a, b *moveNode) {
	w.sandbox(id, "a", proto.StateHibernated)
	a, b = w.nodes["a"], w.nodes["b"]
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noRoom = true
	return a, b
}

// A sandbox that sleeps where there is no room for it wakes on another node, for
// all who ask at once, and each of them gets there what they sent.
func TestWakeElsewhere(t *testing.T) {
	w := newMoveWorld(t)
	a, b := w.asleepWithoutRoom("s1")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprint("from ", i)
			rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", body)
			if rec.Code != http.StatusOK || rec.Header().Get(proto.HeaderNodeFull) != "" {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	if at := w.one("s1", proto.StateHibernated); at != "b" {
		t.Errorf("it is on %s", at)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	got := 0
	for i := range 8 {
		if slices.Contains(b.served, fmt.Sprint("from ", i)) {
			got++
		}
	}
	if got != 8 || len(a.served) != 0 || b.wakes != 1 {
		t.Errorf("b got %d of 8 bodies in %d moves, a %d", got, b.wakes, len(a.served))
	}
}

// Where it can't move, the client hears that there is no room now, and that it
// may try again. The sandbox is where it was.
func TestWakeWithNowhereToGo(t *testing.T) {
	for name, change := range map[string]func(w *moveWorld){
		"the other node is full by the records": func(w *moveWorld) {
			b, err := w.st.GetNode(t.Context(), "b")
			if err != nil {
				t.Fatal(err)
			}
			b.Resources = storedResources(&proto.NodeResources{MemoryMiB: 100, MemoryOvercommit: 1})
			if err := w.st.UpsertNode(t.Context(), b); err != nil {
				t.Fatal(err)
			}
		},
		"the other node has no room": func(w *moveWorld) {
			w.nodes["b"].refuse["reserve"] = &proto.Error{Error: "full", Code: proto.CodeMoveFull}
		},
		"no shared snapshot store": func(w *moveWorld) {
			w.nodes["a"].refuse["ask"] = &proto.Error{Error: "its snapshots are here", Code: proto.CodeMoveUnable}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newMoveWorld(t)
			a, _ := w.asleepWithoutRoom("s1")
			change(w)
			for range 2 {
				rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", "x")
				if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), proto.CodeNodeFull) || rec.Header().Get("Retry-After") == "" || rec.Header().Get(proto.HeaderNodeFull) != "" {
					t.Errorf("%d %s %v", rec.Code, rec.Body, rec.Header())
				}
			}
			if at := w.one("s1", proto.StateHibernated); at != "a" {
				t.Errorf("it is on %s", at)
			}
			a.mu.Lock()
			a.noRoom = false
			a.mu.Unlock()
			if rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", "x"); rec.Code != http.StatusOK {
				t.Errorf("once there is room: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// Nothing leaves the nodes of an owner, not to wake either.
func TestWakeOnOwnNodeStaysThere(t *testing.T) {
	w := newMoveWorld(t)
	w.node("own", 10, "a")
	w.sandbox("s1", "own", proto.StateHibernated)
	w.nodes["own"].noRoom = true
	if rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", "x"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if at := w.one("s1", proto.StateHibernated); at != "own" || len(w.nodes["own"].calls) != 0 {
		t.Errorf("it is on %s, calls %v", at, w.nodes["own"].calls)
	}
}

// What a node does by itself is on record soon after, also when nobody records
// events: else its room would be taken for good by those that sleep.
func TestRoomOfThoseThatSleep(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("s1", "a")
	taken := func() int64 {
		t.Helper()
		load, err := st.LoadByNode(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return load["n1"].Taken.MemoryMiB
	}
	if taken() != proto.DefaultMemoryMiB {
		t.Fatalf("%d MiB are taken", taken())
	}
	now := time.Now()
	s.nodeTells(204, proto.NodeEvent{ID: "evt_1", Type: proto.EventSandboxPaused, SandboxID: "s1", At: now}, proto.NodeEvent{ID: "evt_2", Type: proto.EventSandboxStopped, SandboxID: "s1", At: now})
	if taken() != 0 {
		t.Errorf("%d MiB are taken by one that sleeps", taken())
	}
	s.nodeReported("n1", &[]string{"s1"}, true, map[string]string{"s1": proto.StateRunning}, nil)
	until(t, "it woke, by the heartbeat", func() bool { return taken() == proto.DefaultMemoryMiB })
	until(t, "the check is over", func() bool {
		s.heldMu.Lock()
		defer s.heldMu.Unlock()
		return !s.heldChecks["n1"]
	})
	s.nodeReported("n1", &[]string{"s1"}, true, map[string]string{"s1": proto.StateHibernated}, nil)
	until(t, "it sleeps, by the heartbeat", func() bool { return taken() == 0 })
}

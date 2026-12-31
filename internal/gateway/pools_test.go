package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func labeled(labels string) func(*store.Node, *proto.NodeResources) {
	return func(n *store.Node, _ *proto.NodeResources) {
		if err := n.Labels.Set(labels); err != nil {
			panic(err)
		}
	}
}

func TestPickInPools(t *testing.T) {
	vm1, vm2, metal := sized("vm1", 16, 8, labeled("kind=vm,provider=x")), sized("vm2", 16, 8, labeled("kind=vm,provider=y")), sized("metal", 256, 64, labeled("kind=metal,provider=y"))
	plain, old := sized("plain", 256, 64), store.Node{ID: "old", State: "ready", Runtime: "local", LastHeartbeat: time.Now(), Labels: proto.NodeLabels{"kind": "metal"}}
	own := sized("own", 16, 8, func(n *store.Node, _ *proto.NodeResources) { n.OwnerID = "a" })
	gib := proto.Room{MemoryMiB: 1 << 10, VCPUs: 1}
	full := holding(16, 16<<10, 16)
	starting := full
	starting.Starting, starting.StartingRoom = 16, full.Taken
	kind := func(v string) []proto.NodeLabels { return []proto.NodeLabels{{"kind": v}} }
	vmFirst, vmOnly := &proto.OwnerPools{Prefer: kind("vm")}, &proto.OwnerPools{Allow: kind("vm")}
	cpu := func(n store.Node, name string) store.Node { n.CPUTemplate = name; return n }
	for name, c := range map[string]struct {
		nodes []store.Node
		load  map[string]store.NodeLoad
		w     placing
		want  string // "" = no node
	}{
		"no rule: the most room":            {nodes: []store.Node{vm1, metal}, want: "metal"},
		"the preferred, with less room":     {nodes: []store.Node{vm1, metal}, w: placing{pools: vmFirst}, want: "vm1"},
		"the most room of the preferred":    {nodes: []store.Node{vm1, vm2, metal}, load: map[string]store.NodeLoad{"vm1": holding(8, 8<<10, 8)}, w: placing{pools: vmFirst}, want: "vm2"},
		"another when those are full":       {nodes: []store.Node{vm1, vm2, metal}, load: map[string]store.NodeLoad{"vm1": full, "vm2": full}, w: placing{pools: vmFirst}, want: "metal"},
		"or refused":                        {nodes: []store.Node{vm1, metal}, w: placing{pools: vmFirst, not: map[string]bool{"vm1": true}}, want: "metal"},
		"never another than it may use":     {nodes: []store.Node{vm1, metal, plain, old}, load: map[string]store.NodeLoad{"vm1": full}, w: placing{pools: vmOnly}},
		"which is asked when it only fills": {nodes: []store.Node{vm1, metal}, load: map[string]store.NodeLoad{"vm1": starting}, w: placing{pools: vmOnly}, want: "vm1"},
		"no labels is no pool":              {nodes: []store.Node{plain}, w: placing{pools: vmOnly}},
		"the second choice before the rest": {nodes: []store.Node{plain, vm2, metal}, w: placing{pools: &proto.OwnerPools{Prefer: []proto.NodeLabels{{"provider": "x"}, {"provider": "y", "kind": "vm"}}}}, want: "vm2"},
		// One that doesn't say what it has makes only those of its own pool go by number.
		"an older node in another pool":         {nodes: []store.Node{old, vm1, vm2}, load: map[string]store.NodeLoad{"vm1": holding(1, 15<<10, 1), "vm2": holding(2, 2<<10, 2)}, w: placing{pools: vmFirst}, want: "vm2"},
		"an older node in the same":             {nodes: []store.Node{old, metal, vm1}, load: map[string]store.NodeLoad{"metal": holding(1, 1, 1)}, w: placing{pools: &proto.OwnerPools{Prefer: kind("metal")}}, want: "old"},
		"the nodes of the owner are in no pool": {nodes: []store.Node{own, vm1}, w: placing{on: "a", pools: poolsOf(&store.Owner{Pools: vmOnly}, "a")}, want: "own"},
		"what is being emptied":                 {nodes: []store.Node{vm1, metal}, w: placing{avoid: proto.NodeLabels{"provider": "y"}}, want: "vm1"},
		"only what is being emptied":            {nodes: []store.Node{metal}, w: placing{avoid: proto.NodeLabels{"provider": "y"}}},
		"the same processor before the pool":    {nodes: []store.Node{cpu(vm1, "T2A"), cpu(metal, "T2")}, w: placing{like: &store.Node{CPUTemplate: "T2"}, pools: vmFirst}, want: "metal"},
		"another processor when there is none":  {nodes: []store.Node{cpu(vm1, "T2A")}, w: placing{like: &store.Node{CPUTemplate: "T2"}}, want: "vm1"},
		"and never for a copy":                  {nodes: []store.Node{cpu(vm1, "T2A")}, w: placing{copyOf: &store.Node{Runtime: "local", CPUTemplate: "T2"}}},
	} {
		c.w.room = gib
		n, err := Pick(c.nodes, c.w, c.load, nil, time.Now())
		if n.ID != c.want || (c.want == "") != errors.Is(err, ErrNoCapacity) {
			t.Errorf("%s: %q %v, want %q", name, n.ID, err, c.want)
		}
	}
}

// joinWith joins a node as sp join --label does, and says which labels it has then.
func (s *testServer) joinWith(id, tok, nodeToken, labels string) (code int, l proto.NodeLabels, token string) {
	s.t.Helper()
	rec := s.nodeCall("POST", "register", tok, `{"id":"`+id+`","runtime":"local","labels":`+labels+`}`, nodeToken)
	if rec.Code != 200 {
		return rec.Code, nil, ""
	}
	r := decode[proto.RegisterNodeResponse](s.t, rec.Body.String())
	return 200, r.Labels, r.NodeToken
}

func TestLabelsOfANode(t *testing.T) {
	s, _, _, _ := ownServer(t, store.NewMemory())
	code, l, tok := s.joinWith("new", "join", "", `{"provider":"x","kind":"vm"}`)
	if code != 200 || l.String() != "provider=x,kind=vm" {
		t.Fatal(code, l)
	}
	node := func(want string) {
		t.Helper()
		if n := admIn[proto.AdminNode](s, 200, "GET", "/admin/v1/nodes/new", ""); n.Labels.String() != want {
			t.Errorf("%v, want %s", n.Labels, want)
		}
	}
	node("provider=x,kind=vm")
	n := admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/nodes/new", `{"labels":{"kind":"metal","pool":"big"},"cordoned":true}`)
	if n.Labels.String() != "kind=metal,pool=big" || !n.Cordoned {
		t.Errorf("%+v", n)
	}
	// It starts again with its flags, and sends heartbeats: what somebody set stays.
	if rec := s.nodeCall("POST", "new/heartbeat", tok, `{}`, ""); rec.Code/100 != 2 {
		t.Fatal(rec.Code, rec.Body)
	}
	if code, l, _ = s.joinWith("new", "join", tok, `{"provider":"x","kind":"vm"}`); code != 200 || l.String() != "kind=metal,pool=big" {
		t.Error(code, l)
	}
	node("kind=metal,pool=big")
	admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/nodes/new", `{"labels":{}}`)
	node("")

	for _, labels := range []string{`{"region":"eu"}`, `{"kind":"big"}`, `{"pool":""}`} {
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/nodes/new", `{"labels":`+labels+`}`)
		if code, _, _ := s.joinWith("other", "join", "", labels); code != 400 {
			t.Errorf("joined with %s: %d", labels, code)
		}
	}

	// The machine of a customer is in no pool, whoever says so.
	s.admCode(409, "conflict", "PATCH", "/admin/v1/nodes/mine", `{"labels":{"kind":"vm"}}`)
	s.admCode(409, "conflict", "PATCH", "/admin/v1/owners/a/nodes/mine", `{"labels":{"kind":"vm"}}`)
	made := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/owners/a/join-tokens", `{"max_uses":1}`)
	if code, _, _ := s.joinWith("mine2", made.Token, "", `{"kind":"vm"}`); code != 400 {
		t.Errorf("a node of an owner joined with labels: %d", code)
	}
	if code, _, _ := s.joinWith("mine2", made.Token, "", `{}`); code != 200 {
		t.Errorf("and then without, with the same token: %d", code)
	}
}

// poolServer has the nodes vm and metal, which share their snapshots.
func poolServer(t *testing.T) (s *testServer, vm, metal *machine) {
	t.Helper()
	s = newTestServer(t, store.NewMemory(), func(c *Config) { c.QueuePoll = 10 * time.Millisecond })
	s.addAdmin()
	at := func(kind string) *machine {
		if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: kind, Runtime: "local", State: "ready", SnapshotsShared: true, TokenHash: store.HashKey(kind),
			Features: storedFeatures(proto.NodeFeatures), Labels: proto.NodeLabels{"kind": kind}, LastHeartbeat: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		return s.machine(kind, kind, false)
	}
	return s, at("vm"), at("metal")
}

// Whatever starts a sandbox of an owner keeps to its pools.
func TestOwnersKeepToTheirPools(t *testing.T) {
	s, _, metal := poolServer(t)
	for _, body := range []string{`{"pools":{"allow":[]}}`, `{"pools":{"allow":[{}]}}`, `{"pools":{"prefer":[{"kind":"big"}]}}`, `{"pools":{"prefer":[{"size":"big"}]}}`, `{"pools":{"only":[{"kind":"vm"}]}}`} {
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", body)
	}
	capacity := func(id string, n int) { s.changeNode(id, func(o *store.Node) { o.Capacity = n }) }
	on := func(want, body string) string {
		t.Helper()
		id := s.make("a", body)
		if got := s.nodeOfSandbox(id); got != want {
			t.Fatalf("%s is on %s, want %s", body, got, want)
		}
		return id
	}

	// Virtual machines first, and metal when they are full.
	if o := s.setOwner("a", `{"pools":{"prefer":[{"kind":"vm"}]}}`); o.Pools == nil || o.Pools.Prefer[0].String() != "kind=vm" {
		t.Fatalf("%+v", o)
	}
	on("vm", `{}`)
	first := on("vm", `{}`)
	capacity("vm", 2)
	onMetal := on("metal", `{}`)
	if b := s.want(200, "a", "GET", "/v1/me", ""); strings.Contains(b, "kind") {
		t.Errorf("a client sees which machines there are: %s", b)
	}

	// Never metal.
	s.setOwner("a", `{"pools":{"allow":[{"kind":"vm"}]}}`)
	before := metal.heard()
	if e := s.refused(503, "unavailable", "a", "POST", "/v1/sandboxes", `{}`); !strings.Contains(e.Error, "that this owner may use") {
		t.Errorf("%+v", e)
	}
	s.save("a", first, "saved")
	s.want(503, "a", "POST", "/v1/sandboxes", `{"snapshot":"saved"}`)
	s.want(503, "a", "POST", "/v1/snapshots/import", `{"name":"img","image":"docker.io/library/alpine:3"}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+first+"/fork", `{}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+first+"/fork", `{"count":2,"elsewhere":"allow"}`)
	// What is there already goes on, and its copies go where they may.
	s.want(200, "a", "GET", "/v1/sandboxes/"+onMetal, "")
	s.want(409, "a", "POST", "/v1/sandboxes/"+onMetal+"/fork", `{}`)
	capacity("vm", 3) // for one of two
	s.want(409, "a", "POST", "/v1/sandboxes/"+onMetal+"/fork", `{"count":2,"elsewhere":"allow"}`)
	if e := s.refused(409, "conflict", "a", "POST", "/v1/sandboxes/"+onMetal+"/fork", `{"count":2}`); !strings.Contains(e.Error, "takes no new sandboxes of this owner") {
		t.Errorf("%+v", e)
	}
	for id := range strings.SplitSeq(strings.TrimPrefix(metal.heard(), before), "\n") {
		if strings.HasPrefix(id, "POST /internal/v1/sandboxes ") || strings.Contains(id, "/restore") || strings.Contains(id, "/fork") || strings.Contains(id, "/import") {
			t.Errorf("metal was asked: %s", id)
		}
	}
	capacity("vm", 9)
	copied := decode[proto.Sandbox](t, s.want(201, "a", "POST", "/v1/sandboxes/"+onMetal+"/fork", `{}`))
	if got := s.nodeOfSandbox(copied.ID); got != "vm" {
		t.Errorf("a copy of what is on metal is on %s", got)
	}

	// The rule is that of one owner, and it ends.
	id := s.make("b", `{}`)
	if got := s.nodeOfSandbox(id); got != "metal" { // the fewest
		t.Errorf("that of b is on %s", got)
	}
	if o := s.setOwner("a", `{"pools":{}}`); o.Pools != nil {
		t.Errorf("%+v", o)
	}
	on("metal", `{}`)
}

// One in the queue starts where its owner may go when its turn comes.
func TestQueueKeepsToPools(t *testing.T) {
	old := queueRetry
	queueRetry = 20 * time.Millisecond
	t.Cleanup(func() { queueRetry = old })
	s, _, _ := poolServer(t)
	s.setOwner("a", `{"limits":{"max_sandboxes":1}}`)
	s.changeNode("vm", func(n *store.Node) { n.Cordoned = false; n.Capacity = 1 })
	s.make("b", `{}`)
	s.make("b", `{}`)
	first := s.make("a", `{}`)
	waits := s.queued("a", "")
	s.setOwner("a", `{"pools":{"allow":[{"kind":"vm"}]}}`)
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+first, "")
	time.Sleep(100 * time.Millisecond) // it is tried meanwhile
	if s.nodeOf(waits.ID) == "metal" {
		t.Fatal("it went to metal")
	}
	s.changeNode("vm", func(n *store.Node) { n.Capacity = 9 })
	s.becomes("a", waits.ID, proto.StateRunning)
	if got := s.nodeOfSandbox(waits.ID); got != "vm" {
		t.Errorf("it started on %s", got)
	}
}

func (s *testServer) nodeOf(id string) string {
	sb, _ := s.cfg.Store.GetSandbox(s.t.Context(), id)
	return sb.NodeID
}

// A whole provider went away a moment ago, and its nodes still look fresh: each
// create goes on to one that is there.
func TestCreateLeavesOutWhatCannotBeReached(t *testing.T) {
	s, _, _ := poolServer(t)
	for _, id := range []string{"gone1", "gone2"} {
		if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: id, URL: "http://127.0.0.1:1", Runtime: "local", State: "ready", TokenHash: "h", Features: storedFeatures(proto.NodeFeatures),
			Labels: proto.NodeLabels{"provider": "gone"}, LastHeartbeat: time.Now()}); err != nil {
			t.Fatal(err)
		}
		s.nodes.put(newNodeConn(id, "tok", "http://127.0.0.1:1"))
	}
	s.setOwner("a", `{"pools":{"prefer":[{"provider":"gone"}]}}`)
	id := s.make("a", `{}`)
	if got := s.nodeOfSandbox(id); got != "vm" && got != "metal" {
		t.Errorf("it is on %s", got)
	}
	// With no other, the answer is what happened.
	s.setOwner("a", `{"pools":{"allow":[{"provider":"gone"}]}}`)
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`); rec.Code != http.StatusBadGateway {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if l, err := s.cfg.Store.ListSandboxes(t.Context(), "a"); err != nil || len(l) != 1 {
		t.Errorf("%d on record, %v", len(l), err)
	}
}

func (w *moveWorld) label(id, labels string, change ...func(*store.Node)) {
	w.t.Helper()
	var l proto.NodeLabels
	if labels != "" {
		if err := l.Set(labels); err != nil {
			w.t.Fatal(err)
		}
	}
	if err := w.st.SetNodeLabels(w.t.Context(), id, l); err != nil {
		w.t.Fatal(err)
	}
	for _, c := range change {
		w.changeNode(id, c)
	}
}

// All the nodes of a provider are emptied at once: nothing goes from one of them to
// another, and new sandboxes go elsewhere.
func TestDrainOfAProvider(t *testing.T) {
	w := newMoveWorld(t)
	w.node("c", 10)
	w.node("d", 100)
	for id, l := range map[string]string{"a": "provider=x,zone=1", "b": "provider=x,zone=2", "c": "provider=y", "d": "provider=x,zone=1"} {
		w.label(id, l)
	}
	st, all := w.st, proto.NodeLabels{"provider": "x"}
	for id, node := range map[string]string{"s1": "a", "s2": "a", "s3": "b", "s4": "c"} {
		w.sandbox(id, node, proto.StateRunning)
	}
	answered := func(check bool) {
		t.Helper()
		rs, err := AskDrainAll(t.Context(), st, all, proto.DrainNodeRequest{Check: check, TimeoutSec: 60})
		if err != nil || len(rs) != 3 {
			t.Fatal(rs, err)
		}
		want := store.MoveDone
		if check {
			want = store.MoveChecked
		}
		for _, r := range rs {
			w.until(r.SandboxID+" has an answer", func() bool { return w.request(r.SandboxID).State != store.MoveWaiting })
			if got := w.request(r.SandboxID); got.State != want || got.To != "c" {
				t.Errorf("%+v, want it %s to c", got, want)
			}
		}
	}
	answered(true)
	for _, id := range []string{"a", "b", "d"} {
		if n, _ := st.GetNode(t.Context(), id); n.Cordoned {
			t.Errorf("a check cordoned %s", id)
		}
	}
	answered(false)
	for id, want := range map[string]string{"s1": "c", "s2": "c", "s3": "c", "s4": "c"} {
		if got := w.one(id, proto.StateRunning); got != want {
			t.Errorf("%s is on %s", id, got)
		}
	}
	nodes, err := st.ListNodes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if n, err := Pick(nodes, placing{}, nil, nil, time.Now()); err != nil || n.ID != "c" {
			t.Errorf("a new sandbox goes to %q, %v", n.ID, err)
		}
	}

	if _, err := AskDrainAll(t.Context(), st, proto.NodeLabels{"provider": "z"}, proto.DrainNodeRequest{}); err == nil {
		t.Error("a label that no node has")
	}
	if _, err := AskDrainAll(t.Context(), st, proto.NodeLabels{}, proto.DrainNodeRequest{}); err == nil {
		t.Error("no label is not every node")
	}
	// A node of the same provider that joins meanwhile, and nothing else left.
	w.label("c", "provider=x")
	if err := st.SetNodeCordoned(t.Context(), "b", false); err != nil {
		t.Fatal(err)
	}
	w.ask(store.MoveRequest{SandboxID: "s4", From: "c", Drain: true, Avoid: "provider=x"})
	w.until("s4 stays", func() bool { return w.request("s4").State == store.MoveFailed })
	if got := w.request("s4"); !strings.Contains(got.Note, "has the labels provider=x too") {
		t.Errorf("%+v", got)
	}
}

// A sandbox that moves keeps to the pools of its owner, also when somebody names
// the node.
func TestMovesKeepToPools(t *testing.T) {
	w := newMoveWorld(t)
	c := w.node("c", 10)
	w.label("a", "kind=vm")
	w.label("b", "kind=metal")
	w.sandbox("s1", "a", proto.StateRunning)
	allow := func(p proto.OwnerPools) {
		t.Helper()
		if _, err := w.st.SetOwner(t.Context(), "a", store.OwnerChange{Pools: &p}); err != nil {
			t.Fatal(err)
		}
	}
	allow(proto.OwnerPools{Allow: []proto.NodeLabels{{"kind": "vm"}}})
	for _, to := range []string{"", "b"} {
		w.ask(store.MoveRequest{SandboxID: "s1", From: "a", To: to})
		w.until("it stays", func() bool { return w.request("s1").State == store.MoveFailed })
		if got := w.request("s1"); !strings.Contains(got.Note, "owner may use none") {
			t.Errorf("%+v", got)
		}
	}
	if got := w.one("s1", proto.StateRunning); got != "a" {
		t.Errorf("it is on %s", got)
	}
	// It sleeps, has no room to wake, and only metal has: it sleeps on.
	w.sandbox("s2", "a", proto.StateHibernated)
	a := w.nodes["a"]
	a.mu.Lock()
	a.noRoom = true
	a.mu.Unlock()
	if rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s2/files?path=/f", "body"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if got := w.one("s2", proto.StateHibernated); got != "a" {
		t.Errorf("s2 is on %s", got)
	}
	w.label("c", "kind=vm")
	w.until("s2 wakes", func() bool {
		return w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s2/files?path=/f", "body").Code == http.StatusOK
	})
	if own, _, _ := c.where("s2"); own == "" {
		t.Error("c doesn't have it")
	}
}

// Only a node with the processor that a sandbox slept on is asked to wake it.
func TestWakeAsksTheSameProcessor(t *testing.T) {
	w := newMoveWorld(t)
	c := w.node("c", 10)
	w.sandbox("s1", "a", proto.StateHibernated)
	cpu := func(id, name string) { w.changeNode(id, func(n *store.Node) { n.CPUTemplate = name }) }
	cpu("a", "T2")
	cpu("b", "T2A")
	cpu("c", "T2A")
	a, b := w.nodes["a"], w.nodes["b"]
	a.mu.Lock()
	a.noRoom = true
	a.mu.Unlock()
	put := func() int {
		return w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", "body").Code
	}
	if code := put(); code != http.StatusServiceUnavailable {
		t.Errorf("%d", code)
	}
	cpu("c", "T2")
	w.until("it wakes", func() bool { return put() == http.StatusOK })
	if own, _, _ := c.where("s1"); own == "" {
		t.Error("c doesn't have it")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.calls) != 0 {
		t.Errorf("b was asked: %v", b.calls)
	}
}

func TestLostNodeGoesToTheSameProcessor(t *testing.T) {
	w := newLostWorld(t)
	w.node("c", 10)
	w.node("d", 10)
	for id, name := range map[string]string{"a": "T2", "b": "T2A", "c": "T2", "d": "T2"} {
		if id != "a" {
			w.share(id)
		}
		w.changeNode(id, func(n *store.Node) { n.CPUTemplate = name })
	}
	w.label("b", "kind=vm") // preferred, but it could not wake it
	if _, err := w.st.SetOwner(t.Context(), "a", store.OwnerChange{Pools: &proto.OwnerPools{Prefer: []proto.NodeLabels{{"kind": "vm"}}}}); err != nil {
		t.Fatal(err)
	}
	w.asleep("s1", "rec", "rec")
	if got := w.lose("s1", store.MoveDone, store.MoveRequest{}); got.To != "c" {
		t.Errorf("%+v", got)
	}
	w.on("s1", "c", proto.StateHibernated)
}

func TestPoolsInTheAnswers(t *testing.T) {
	s, _, _ := poolServer(t)
	s.setOwner("a", `{"pools":{"allow":[{"kind":"vm"}]},"limits":{"max_sandboxes":3}}`)
	o := admIn[map[string]json.RawMessage](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{}}`)
	if got := string(o["pools"]); got != `{"allow":[{"kind":"vm"}]}` {
		t.Errorf("other changes leave it: %s", got)
	}
}

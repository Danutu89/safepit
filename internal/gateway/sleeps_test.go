package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// lostWorld is a moveWorld whose nodes share a bucket. The node a sends no
// heartbeats any more, and what it had is still there, as on a node that is cut off.
type lostWorld struct {
	*moveWorld
	bucket map[string]string // the test changes it between the takeovers
}

func newLostWorld(t *testing.T) *lostWorld {
	t.Helper()
	w := &lostWorld{moveWorld: newMoveWorld(t), bucket: map[string]string{}}
	for id := range w.nodes {
		w.share(id)
	}
	w.changeNode("a", func(n *store.Node) { n.LastHeartbeat = time.Now().Add(-time.Hour) })
	return w
}

func (w *lostWorld) share(id string) {
	w.changeNode(id, func(n *store.Node) { n.SnapshotsShared = true })
	n := w.nodes[id]
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bucket = w.bucket
}

// asleep is a sandbox of a that sleeps, with the record rec in the bucket and in the
// row. "" is none.
func (w *lostWorld) asleep(id, inBucket, inRow string) {
	w.t.Helper()
	w.sandbox(id, "a", proto.StateHibernated)
	if inBucket != "" {
		w.bucket[id] = inBucket
	}
	if inRow != "" {
		w.says("a", id, inRow, 5, store.SleepSet)
	}
}

func (w *lostWorld) says(node, id, sleep string, n int64, want store.SleepIs) {
	w.t.Helper()
	if is, _, err := w.st.SetSleep(w.t.Context(), node, id, sleep, n); is != want || err != nil {
		w.t.Fatalf("%s says %q of %s: %v, %v, want %v", node, sleep, id, is, err, want)
	}
}

func (w *lostWorld) lose(id, state string, r store.MoveRequest) store.MoveRequest {
	w.t.Helper()
	r.SandboxID, r.From, r.Lost = id, "a", true
	w.ask(r)
	w.until("the takeover of "+id+" ended", func() bool { return w.request(id).State != store.MoveWaiting })
	got := w.request(id)
	if got.State != state {
		w.t.Fatalf("%s: %+v, want %s", id, got, state)
	}
	return got
}

// on checks whose the sandbox is, and that no move has it.
func (w *lostWorld) on(id, node, state string) {
	w.t.Helper()
	w.until(id+" is settled", func() bool {
		for _, n := range w.nodes {
			if _, gone, arriving := n.where(id); gone+arriving != "" {
				return false
			}
		}
		return true
	})
	sb, err := w.st.GetSandbox(w.t.Context(), id)
	if err != nil || sb.NodeID != node || sb.MoveID != "" || sb.State != state {
		w.t.Errorf("%s: %+v, %v, want it %s on %s", id, sb, err, state, node)
	}
	for name, n := range w.nodes {
		if own, _, _ := n.where(id); name != "a" && (own != "") != (name == node) {
			w.t.Errorf("%s has %s: %q", name, id, own)
		}
	}
}

func TestLostNodeIsTakenOver(t *testing.T) {
	w := newLostWorld(t)
	w.asleep("s1", "rec", "rec")
	w.sandbox("ran", "a", proto.StateRunning)
	w.sandbox("paused", "a", proto.StatePaused)
	if got := w.lose("s1", store.MoveDone, store.MoveRequest{}); got.To != "b" {
		t.Errorf("%+v", got)
	}
	w.on("s1", "b", proto.StateHibernated)
	for _, id := range []string{"ran", "paused"} {
		if got := w.lose(id, store.MoveLost, store.MoveRequest{}); got.Note != nodeGivenUp {
			t.Errorf("%+v", got)
		}
		w.on(id, "a", proto.StateLost)
	}

	// The lost node says something of it late: it doesn't count.
	w.says("a", "s1", "late", 1<<60, store.SleepForeign)
	// And asked once more, as by a gateway that could not write down that it was done.
	if got := w.lose("s1", store.MoveDone, store.MoveRequest{}); got.To != "b" {
		t.Errorf("%+v", got)
	}

	// It comes back, and is told to forget what is not its own; what it still has it keeps.
	w.sandbox("kept", "a", proto.StateRunning)
	w.changeNode("a", func(n *store.Node) { n.LastHeartbeat = time.Now() })
	a := w.nodes["a"]
	all := []string{"kept", "paused", "ran", "s1"}
	if err := w.checkHeld(t.Context(), "a", all, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range all {
		if own, _, _ := a.where(id); (own != "") != (id == "kept") {
			t.Errorf("a has %s: %q", id, own)
		}
	}
	w.on("s1", "b", proto.StateHibernated)
	w.on("ran", "a", proto.StateLost)
	w.on("kept", "a", proto.StateRunning)
}

// A takeover is refused with what the operator can do about it, and changes nothing.
func TestTakeoverThatCannotBe(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(w *lostWorld)
		until time.Duration
		note  string
	}{
		"it is there and has it": {set: func(w *lostWorld) {
			w.changeNode("a", func(n *store.Node) { n.LastHeartbeat = time.Now() })
		}, note: "sp node drain"},
		"it sends heartbeats but can't be asked": {set: func(w *lostWorld) {
			w.changeNode("a", func(n *store.Node) { n.LastHeartbeat = time.Now() })
			w.Server.nodes.put(w.newNodeConn("a", "tok", "http://127.0.0.1:1"))
		}, note: "not lost"},
		"snapshots on its disk": {set: func(w *lostWorld) {
			w.changeNode("a", func(n *store.Node) { n.SnapshotsShared = false })
		}, note: "on the disk of its node"},
		"an old version": {set: func(w *lostWorld) {
			w.changeNode("a", func(n *store.Node) { n.Features = storedFeatures([]string{proto.NodeFeatureMove}) })
		}, note: "doesn't keep its record in the bucket"},
		"a later sleep in the bucket": {set: func(w *lostWorld) { w.bucket["s1"] = "later" }, note: "--accept-unreported"},
		"no record in the bucket":     {set: func(w *lostWorld) { delete(w.bucket, "s1") }, note: "no longer has the record"},
		"the other node is cordoned": {set: func(w *lostWorld) {
			if err := w.st.SetNodeCordoned(w.t.Context(), "b", true); err != nil {
				w.t.Fatal(err)
			}
		}, until: 60 * time.Millisecond, note: "no other node"},
		"no node that can": {set: func(w *lostWorld) {
			w.changeNode("b", func(n *store.Node) { n.Features = storedFeatures([]string{proto.NodeFeatureMove}) })
		}, until: 60 * time.Millisecond, note: "no other node"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newLostWorld(t)
			w.asleep("s1", "rec", "rec")
			c.set(w)
			r := store.MoveRequest{}
			if c.until > 0 {
				r.Until = time.Now().Add(c.until)
			}
			if got := w.lose("s1", store.MoveFailed, r); !strings.Contains(got.Note, c.note) {
				t.Errorf("%q, want %q", got.Note, c.note)
			}
			w.on("s1", "a", proto.StateHibernated)
			if sb, _ := w.st.GetSandbox(t.Context(), "s1"); sb.Sleep != "rec" {
				t.Errorf("the row says %q now", sb.Sleep)
			}
		})
	}

	// Nor is anything taken from the node of an owner, or given to it.
	w := newLostWorld(t)
	w.node("own", 100, "a")
	w.share("own")
	w.sandbox("theirs", "own", proto.StateHibernated)
	w.bucket["theirs"] = "rec"
	w.ask(store.MoveRequest{SandboxID: "theirs", From: "own", Lost: true})
	w.until("it failed", func() bool { return w.request("theirs").State == store.MoveFailed })
	if got := w.request("theirs").Note; !strings.Contains(got, "belongs to an owner") {
		t.Errorf("%q", got)
	}
	w.asleep("s1", "rec", "rec")
	if got := w.lose("s1", store.MoveDone, store.MoveRequest{}); got.To != "b" {
		t.Errorf("given to %s", got.To)
	}

	// What ran may have fallen asleep while no gateway answered: it isn't given up
	// as lost either before somebody says so.
	w = newLostWorld(t)
	w.sandbox("ran", "a", proto.StateRunning)
	w.bucket["ran"] = "unsaid"
	if got := w.lose("ran", store.MoveFailed, store.MoveRequest{}); !strings.Contains(got.Note, "--accept-unreported") {
		t.Errorf("%+v", got)
	}
	w.on("ran", "a", proto.StateRunning)
	w.lose("ran", store.MoveDone, store.MoveRequest{Unreported: true})
	w.until("b has it", func() bool { own, _, _ := w.nodes["b"].where("ran"); return own == proto.StateHibernated })
	if sb, _ := w.st.GetSandbox(t.Context(), "ran"); sb.NodeID != "b" {
		t.Errorf("%+v", sb)
	}
}

// A node that came back without its data is as good as lost, and one whose access was
// taken away too.
func TestTakeoverFromAnEmptyNode(t *testing.T) {
	w := newLostWorld(t)
	w.asleep("s1", "rec", "rec")
	w.asleep("s2", "rec", "rec")
	w.sandbox("ran", "a", proto.StateRunning)
	a := w.nodes["a"]
	a.mu.Lock()
	clear(a.has)
	a.mu.Unlock()
	w.changeNode("a", func(n *store.Node) { n.LastHeartbeat = time.Now() })
	for range 2 {
		if err := w.checkHeld(t.Context(), "a", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	w.on("s1", "a", proto.StateHibernated) // a person decides
	w.on("ran", "a", proto.StateLost)
	w.lose("s1", store.MoveDone, store.MoveRequest{})
	w.on("s1", "b", proto.StateHibernated)

	a.mu.Lock()
	a.has["s2"] = proto.StateHibernated
	a.mu.Unlock()
	w.changeNode("a", func(n *store.Node) { n.State = "revoked" })
	w.lose("s2", store.MoveDone, store.MoveRequest{})
	w.on("s2", "b", proto.StateHibernated)
}

// Whichever call is lost, before or after the node did it, one node has the sandbox,
// and a later try gives it away.
func TestTakeoverCutAtEachStep(t *testing.T) {
	for _, step := range []string{"take", "settle"} {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, done %v", step, done), func(t *testing.T) {
				w := newLostWorld(t)
				w.asleep("s1", "rec", "rec")
				b := w.nodes["b"]
				if done {
					b.cut = step
				} else {
					b.lostBefore = step
				}
				w.ask(store.MoveRequest{SandboxID: "s1", From: "a", Lost: true, Until: time.Now().Add(100 * time.Millisecond)})
				w.until("it ended", func() bool { return w.request("s1").State != store.MoveWaiting })
				b.mu.Lock()
				b.cut, b.lostBefore = "", ""
				b.mu.Unlock()
				w.until("b is in no move", func() bool {
					m := b.heartbeat()
					w.settleMoves("b", m)
					return len(m) == 0
				})
				if w.request("s1").State != store.MoveDone {
					w.on("s1", "a", proto.StateHibernated)
					w.lose("s1", store.MoveDone, store.MoveRequest{})
				}
				w.on("s1", "b", proto.StateHibernated)
			})
		}
	}
}

// A gateway dies in the middle. While its mark is on the row the lost node can't have
// its sleep cleared, so it can't wake the sandbox either; afterwards it can.
func TestTakeoverOfAGatewayThatIsGone(t *testing.T) {
	w := newLostWorld(t)
	w.asleep("s1", "rec", "rec")
	if ok, err := w.st.(store.LeaseStore).AcquireLease(t.Context(), destroyMark("s1"), "dead", 50*time.Millisecond, time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := w.st.BeginTakeover(t.Context(), "s1", "m", "a", "b", "rec", 5); err != nil {
		t.Fatal(err)
	}
	b := w.nodes["b"]
	b.mu.Lock()
	b.in["s1"], b.moves["s1"] = proto.StateHibernated, "m"
	b.mu.Unlock()
	w.says("a", "s1", "", 6, store.SleepMoving)
	time.Sleep(60 * time.Millisecond)
	if err := w.endDeadMoves(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.on("s1", "a", proto.StateHibernated)
	w.says("a", "s1", "", 6, store.SleepSet)

	// From here the takeover comes too late: a may run it.
	if err := w.st.BeginTakeover(t.Context(), "s1", "m2", "a", "b", "rec", 5); err == nil {
		t.Error("taken by what the row said before the wake")
	}
	w.lose("s1", store.MoveFailed, store.MoveRequest{})
	w.on("s1", "a", proto.StateHibernated)
}

// A node is only told to forget what is really not its own by the time that it is told.
func TestForgetLooksAgain(t *testing.T) {
	w := newLostWorld(t)
	w.changeNode("a", func(n *store.Node) { n.LastHeartbeat = time.Now() })
	w.sandbox("mine", "a", proto.StateRunning)
	w.sandbox("lost", "a", proto.StateRunning)
	if _, err := w.markLost(t.Context(), store.Sandbox{ID: "lost", NodeID: "a", State: proto.StateRunning}, "it crashed"); err != nil {
		t.Fatal(err)
	}
	w.sandbox("held", "b", proto.StateRunning)
	w.sandbox("moving", "b", proto.StateRunning)
	w.sandbox("theirs", "b", proto.StateRunning)
	if ok, err := w.st.(store.LeaseStore).AcquireLease(t.Context(), destroyMark("held"), "other", time.Minute, time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := w.st.BeginMove(t.Context(), "moving", "m", "b", "a"); err != nil {
		t.Fatal(err)
	}
	a := w.nodes["a"]
	ids := []string{"held", "lost", "mine", "moving", "nobody", "theirs"}
	a.mu.Lock()
	for _, id := range ids {
		a.has[id] = proto.StateRunning
	}
	a.mu.Unlock()
	nc, err := w.resolveNode(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if left := w.forgetForeign(t.Context(), nc, ids); !slices.Equal(left, []string{"nobody"}) {
		t.Errorf("left: %v", left)
	}
	for _, id := range ids {
		if own, _, _ := a.where(id); (own == "") != (id == "theirs") {
			t.Errorf("a has %s: %q", id, own)
		}
	}
}

func TestSleepsRoute(t *testing.T) {
	w := newLostWorld(t)
	for _, id := range []string{"s1", "s2", "s3"} {
		w.sandbox(id, "a", proto.StateHibernated)
	}
	w.sandbox("other", "b", proto.StateHibernated)
	w.says("a", "s2", "x", 9, store.SleepSet)
	if err := w.st.BeginMove(t.Context(), "s3", "m", "a", "b"); err != nil {
		t.Fatal(err)
	}
	const token = "sbn_a"
	w.changeNode("a", func(n *store.Node) { n.TokenHash = store.HashKey(token) })
	post := func(node, token, body string) (int, proto.SleepsAnswer) {
		t.Helper()
		rec := w.nodeCall("POST", node+"/sleeps", token, body, "")
		var a proto.SleepsAnswer
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, a
	}
	code, a := post("a", token, `{"sandboxes":{"s1":{"sleep":"r","n":3},"s2":{"sleep":"y","n":4},"s3":{"sleep":"r","n":3},"other":{"sleep":"r","n":3},"nope":{"sleep":"r","n":3}}}`)
	if code != 200 || a.Behind["s2"] != 9 || !slices.Equal(a.Moving, []string{"s3"}) || !slices.Equal(a.Foreign, []string{"other"}) || !slices.Equal(a.Gone, []string{"nope"}) {
		t.Errorf("%d %+v", code, a)
	}
	for id, want := range map[string]string{"s1": "r", "s2": "x", "s3": "", "other": ""} {
		if sb, _ := w.st.GetSandbox(t.Context(), id); sb.Sleep != want {
			t.Errorf("%s: %q, want %q", id, sb.Sleep, want)
		}
	}
	if code, _ := post("b", token, `{"sandboxes":{"other":{"sleep":"r","n":3}}}`); code != http.StatusUnauthorized && code != http.StatusNotFound {
		t.Errorf("a node says something for another one: %d", code)
	}
	many := map[string]proto.SleepReport{}
	for i := range proto.MaxSleeps + 1 {
		many[fmt.Sprint("s", i)] = proto.SleepReport{N: 1}
	}
	b, _ := json.Marshal(proto.SleepsRequest{Sandboxes: many})
	for _, body := range []string{string(b), `{"sandboxes":{"s1":{"sleep":"` + strings.Repeat("x", 65) + `","n":9}}}`, `{"sandboxes":{"s1":{"sleep":"a\u0000","n":9}}}`} {
		if code, _ := post("a", token, body); code != http.StatusBadRequest {
			t.Errorf("%.60s: %d", body, code)
		}
	}
}

func TestAdminLosesANode(t *testing.T) {
	w := newLostWorld(t)
	w.asleep("s1", "rec", "rec")
	w.sandbox("ran", "a", proto.StateRunning)
	s := w.testServer
	s.addAdmin()
	s.admCode(400, "invalid_request", "POST", "/admin/v1/nodes/a/lost", `{}`)
	s.admCode(400, "invalid_request", "POST", "/admin/v1/nodes/a/lost", `{"confirm":"b"}`)
	s.admCode(400, "invalid_request", "POST", "/admin/v1/nodes/a/lost", `{"confirm":"a","timeout_sec":-1}`)
	s.admCode(404, "not_found", "POST", "/admin/v1/nodes/nope/lost", `{"confirm":"nope"}`)
	s.admCode(404, "not_found", "GET", "/admin/v1/nodes/nope/lost", "")
	if d := admIn[proto.LostNode](s, 200, "GET", "/admin/v1/nodes/a/lost", ""); len(d.Moves) != 0 {
		t.Errorf("before: %+v", d)
	}
	if d := admIn[proto.LostNode](s, 202, "POST", "/admin/v1/nodes/a/lost", `{"confirm":"a"}`); len(d.Moves) != 2 || !d.Moves[0].NodeLost || d.Node.Cordoned {
		t.Errorf("%+v", d)
	}
	states := map[string]string{}
	w.until("it ended", func() bool {
		clear(states)
		for _, m := range admIn[proto.LostNode](s, 200, "GET", "/admin/v1/nodes/a/lost", "").Moves {
			states[m.SandboxID] = m.State
		}
		return len(states) == 2 && states["s1"] != store.MoveWaiting && states["ran"] != store.MoveWaiting
	})
	if states["s1"] != store.MoveDone || states["ran"] != store.MoveLost {
		t.Errorf("%v", states)
	}
	w.on("s1", "b", proto.StateHibernated)

	w.node("own", 10, "a")
	s.admCode(409, "conflict", "POST", "/admin/v1/nodes/own/lost", `{"confirm":"own"}`)
	if _, err := AskLost(t.Context(), w.st, "own", proto.LoseNodeRequest{}); !errors.Is(err, errOwnNode) {
		t.Errorf("%v", err)
	}
}

// A gateway of another version may not have the lost node ask before it wakes one.
func TestNoTakeoverBesideAnotherVersion(t *testing.T) {
	w := newLostWorld(t)
	w.baseCancel() // the test does the rounds
	w.replicaStore = w.st.(store.ReplicaStore)
	w.asleep("s1", "rec", "rec")
	now := time.Now().UTC()
	other := store.Replica{ID: "other", Version: "0.0.1", StartedAt: now, HeartbeatAt: now}
	if err := w.replicaStore.RegisterReplica(t.Context(), other, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.ask(store.MoveRequest{SandboxID: "s1", From: "a", Lost: true})
	round := func() {
		t.Helper()
		var wg sync.WaitGroup
		if err := w.runMoves(t.Context(), &wg, time.Now()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
	}
	round()
	if got := w.request("s1"); got.State != store.MoveWaiting || !strings.Contains(got.Note, "other is of another version") {
		t.Errorf("%+v", got)
	}
	if calls := w.nodes["b"].calls; len(calls) != 0 {
		t.Errorf("calls to b: %v", calls)
	}
	other.Version = version.Version
	if err := w.replicaStore.RegisterReplica(t.Context(), other, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	round()
	if got := w.request("s1"); got.State != store.MoveDone {
		t.Errorf("%+v", got)
	}
}

// The node that took it has no room when somebody uses it: it goes on to one that has.
func TestTakenOverAndMovedToWake(t *testing.T) {
	w := newLostWorld(t)
	w.asleep("s1", "rec", "rec")
	w.lose("s1", store.MoveDone, store.MoveRequest{})
	w.on("s1", "b", proto.StateHibernated)
	c := w.node("c", 10)
	w.share("c")
	b := w.nodes["b"]
	b.mu.Lock()
	b.noRoom = true
	b.mu.Unlock()
	if rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", "body"); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if own, _, _ := c.where("s1"); own == "" {
		t.Error("c doesn't have it")
	}
	if sb, _ := w.st.GetSandbox(t.Context(), "s1"); sb.NodeID != "c" {
		t.Errorf("%+v", sb)
	}
}

func TestGivenUpHasItsOwnLabel(t *testing.T) {
	if got := metrics.LostReason(nodeGivenUp); got != "node_lost" {
		t.Errorf("%q", got)
	}
}

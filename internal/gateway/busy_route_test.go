package gateway

import (
	"net/http"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// All tunnels of a node are in use when its replica writes its routes. The other
// replica still finds the way, and a request waits there for the next tunnel.
func TestBusyNodeIsStillReachedOverItsReplica(t *testing.T) {
	st := store.NewMemory()
	one, two := newReplica(t, st, "r1", nil), newReplica(t, st, "r2", nil)
	n := newFarNode(t, one, serveNode(t, one.Handler()), "n1", 1)
	nc := one.parked("n1", 1)
	one.noteTunnel("n1")
	two.addSandbox("sb1", "a")

	n.mu.Lock()
	n.dead = true // it opens no other tunnel for now
	n.mu.Unlock()
	if _, err := nc.take(t.Context()); err != nil {
		t.Fatal(err)
	}
	one.syncRoutesNow(t.Context())

	got := make(chan int, 1)
	go func() {
		got <- two.call(t.Context(), "a", "POST", "/v1/sandboxes/sb1/exec", `{"shell":"true"}`).Code
	}()
	for deadline := time.Now().Add(5 * time.Second); nc.waiting.Load() == 0; time.Sleep(time.Millisecond) {
		select {
		case code := <-got:
			t.Fatalf("answered %d at once, although the node is there", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the request doesn't wait at the replica of the node")
		}
	}
	n.mu.Lock()
	n.dead = false
	n.mu.Unlock()
	n.open()
	if code := <-got; code != http.StatusOK {
		t.Errorf("with the next tunnel: %d", code)
	}
}

// The route of a busy node is the last choice: not when another replica has a
// tunnel parked, and not instead of the wait for a tunnel here.
func TestBusyRouteIsTheLastChoice(t *testing.T) {
	st := store.NewMemory()
	reps := map[string]*testServer{}
	conns := map[string]*nodeConn{}
	for _, id := range []string{"r1", "r2", "r3"} {
		reps[id] = newReplica(t, st, id, nil)
	}
	tok := reps["r1"].register("n1", "")
	for id, s := range reps {
		if _, ok := s.nodes.get("n1"); !ok && id != "r3" {
			s.nodes.put(s.newNodeConn("n1", tok, ""))
		}
		conns[id], _ = s.nodes.get("n1")
	}
	sync := func() {
		for _, s := range reps {
			s.syncRoutesNow(t.Context())
		}
	}
	way := func(from string) string {
		t.Helper()
		nc, err := reps[from].resolveNode(t.Context(), "n1")
		if err != nil {
			return "none"
		}
		if nc == conns[from] {
			return "here"
		}
		reps[from].relayMu.Lock()
		defer reps[from].relayMu.Unlock()
		for key, relay := range reps[from].relayConns {
			if relay == nc {
				return key[len("relay|"):len("relay|r1")]
			}
		}
		return "?"
	}
	use := func(id string) {
		t.Helper()
		if _, err := conns[id].take(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if sync(); way("r3") != "none" {
		t.Error("a replica that never had a tunnel offers a way")
	}
	parkTCP(t, conns["r1"])
	parkTCP(t, conns["r2"])
	use("r1")
	if sync(); way("r3") != "r2" || way("r1") != "r2" {
		t.Errorf("with a tunnel at r2 the way is %s, and %s from r1", way("r3"), way("r1"))
	}
	use("r2")
	if sync(); way("r3") != "r1" || way("r1") != "here" || way("r2") != "here" {
		t.Errorf("all in use: %s, and %s and %s from those that wait for the next one", way("r3"), way("r1"), way("r2"))
	}
	if !reps["r3"].nodeConnected(t.Context(), "n1") || reps["r1"].nodeAway(t.Context(), "n1") {
		t.Error("a busy node gets no new sandbox")
	}
	conns["r1"].emptyFor(goneAfter)
	if sync(); way("r3") != "r2" || way("r1") != "r2" {
		t.Errorf("no tunnel for long at r1: %s, and %s from there", way("r3"), way("r1"))
	}
	conns["r2"].emptyFor(goneAfter)
	if sync(); way("r3") != "none" || way("r1") != "here" {
		t.Errorf("the node is gone: %s, and %s from r1", way("r3"), way("r1"))
	}
}

package node

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/snapshot/snaptest"
)

func spacesOf(t *testing.T, n keptNode) []string {
	t.Helper()
	code, body := callNode(t, n.Handler(), "GET", "/internal/v1/spaces", nil)
	var got proto.Spaces
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK || got.SandboxIDs == nil {
		t.Fatalf("%d %s %v", code, body, err)
	}
	return got.SandboxIDs
}

// clearSpace returns the status of the answer.
func clearSpace(t *testing.T, n keptNode, id string) int {
	t.Helper()
	code, _ := callNode(t, n.Handler(), "DELETE", "/internal/v1/spaces/"+id, nil)
	return code
}

func putKeys(b *snaptest.Bucket, keys ...string) {
	for _, k := range keys {
		b.Put(k, []byte("x"))
	}
}

// A node deletes all that one sandbox has in the bucket, and nothing beside it.
func TestDeleteSpace(t *testing.T) {
	p, b, _, _ := sealedPair(t)
	gone := []string{"sandboxes/s1/hibernate/manifest.json", "sandboxes/s1/packs/1", "sandboxes/s1/sleep/5-x", "sandboxes/s1/fork/manifest.json", "sandboxes/s1/mem.hot"}
	stay := []string{"bases/b1/x", "sandboxes/s1-b/x", "sandboxes/s10/fork/manifest.json", "sandboxes/what is it/x", "snapshots/s1/manifest.json", "templates/s1/x"}
	putKeys(b, append(gone, stay...)...)
	if got := spacesOf(t, p.a); !slices.Equal(got, []string{"s1", "s1-b", "s10"}) {
		t.Fatalf("the bucket has files of %v", got)
	}
	for _, id := range []string{"..", "%2e%2e", "s1%2Fhibernate", "s1%2F..%2Fs10", "what%20is%20it", "*", "%00"} {
		if code := clearSpace(t, p.a, id); code/100 == 2 {
			t.Errorf("%q: %d", id, code)
		}
	}
	if n := len(b.Keys("")); n != len(gone)+len(stay) {
		t.Fatalf("%d objects left", n)
	}
	// Twice, from any node: the second finds nothing.
	for _, n := range []keptNode{p.a, p.b} {
		if code := clearSpace(t, n, "s1"); code != http.StatusNoContent {
			t.Fatalf("%d", code)
		}
		if got := b.Keys(""); !slices.Equal(got, stay) {
			t.Fatalf("left: %v, want %v", got, stay)
		}
	}
}

// The gateway may be wrong: what a node has, or what a move brings to it, it does not
// delete.
func TestDeleteSpaceOfOneThatIsHere(t *testing.T) {
	w := newLostWorld(t)
	if code := clearSpace(t, w.a, "sb1"); code != http.StatusConflict {
		t.Errorf("of one that runs: %d", code)
	}
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	was := len(w.bucket.Keys("sandboxes/sb1/"))
	if code := clearSpace(t, w.a, "sb1"); code != http.StatusConflict || was == 0 {
		t.Errorf("of one that sleeps: %d, with %d objects", code, was)
	}
	sb := w.row(t)
	w.a.killed(t)
	os.RemoveAll(w.a.disk.state)
	if err := w.g.st.BeginTakeover(t.Context(), "sb1", moveID, sb.NodeID, "n2", sb.Sleep, sb.SleepN); err != nil {
		t.Fatal(err)
	}
	w.g.give("sb1", "n1", "n2")
	mustStep[proto.MoveTaken](t, w.b, "sb1", "take", proto.MoveTake{MoveID: moveID, Sleep: sb.Sleep, N: sb.SleepN})
	if code := clearSpace(t, w.b, "sb1"); code/100 == 2 {
		t.Errorf("of one that is being taken: %d", code)
	}
	if n := len(w.bucket.Keys("sandboxes/sb1/")); n != was {
		t.Fatalf("%d objects of %d", n, was)
	}
	if err := w.g.st.FinishMove(t.Context(), "sb1", moveID); err != nil {
		t.Fatal(err)
	}
	w.g.give("sb1", "n2")
	settle(t, w.b, "sb1", true)
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "kept")
}

// After each step of a move, neither node deletes the files of the sandbox: before it
// arrives, B has only a place for it.
func TestDeleteSpaceDuringAMove(t *testing.T) {
	p, b, g, _ := sealedPair(t)
	g.give("sb1", "n1", "n2")
	createNoted(t, p.a, "sb1")
	putKeys(b, "sandboxes/sb1/hibernate/x")
	check := func(step string) {
		t.Helper()
		for _, n := range []keptNode{p.a, p.b} {
			if code := clearSpace(t, n, "sb1"); code/100 == 2 {
				t.Errorf("after %s, %s: %d", step, n.ID(), code)
			}
		}
		if len(b.Keys("sandboxes/sb1/")) == 0 {
			t.Fatalf("after %s: its files are gone", step)
		}
	}
	o := mustStep[proto.MoveOffer](t, p.a, "sb1", "ask", proto.MoveAsk{MoveID: moveID})
	mustStep[struct{}](t, p.b, "sb1", "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs})
	check("reserve")
	mustStep[proto.MoveBundle](t, p.a, "sb1", "out", proto.MoveOut{MoveID: moveID, To: "n2", Key: moveKey})
	check("out")
}

// Cut after each object, the deletion leaves nothing that passes for a snapshot, and
// the next one takes the rest.
func TestDeleteSpaceIsCut(t *testing.T) {
	for cut := range 100 {
		w := newLostWorld(t)
		putToSleep(t, w.a, "sb1")
		round(t, w.a)
		w.a.killed(t)
		putKeys(w.bucket, "sandboxes/live/hibernate/manifest.json")
		var done atomic.Int64 // the node deletes several at once
		w.bucket.Before(func(method, key string) bool {
			if method != "DELETE" {
				return true
			}
			return done.Add(1) <= int64(cut)
		})
		code := clearSpace(t, w.b, "sb1")
		w.bucket.Before(nil)
		left := w.bucket.Keys("sandboxes/sb1/")
		if whole := code == http.StatusNoContent; whole != (len(left) == 0) {
			t.Fatalf("cut after %d: %d, left %v", cut, code, left)
		}
		if cut > 0 && slices.ContainsFunc(left, func(k string) bool { return strings.HasSuffix(k, "/manifest.json") }) {
			t.Fatalf("cut after %d, and the manifest is still there: %v", cut, left)
		}
		again := clearSpace(t, w.b, "sb1")
		if got := w.bucket.Keys(""); again != http.StatusNoContent || !slices.Equal(got, []string{"sandboxes/live/hibernate/manifest.json"}) {
			t.Fatalf("cut after %d, then again: %d, left %v", cut, again, got)
		}
		if code == http.StatusNoContent {
			if cut < 3 {
				t.Fatalf("there were only %d objects", cut)
			}
			return
		}
	}
	t.Fatal("never done")
}

// A node with a store of its own has nothing to say about it.
func TestSpacesOfADisk(t *testing.T) {
	d, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Put(t.Context(), "sandboxes/s1/x", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "n", Runtime: rt, Snapshots: d})
	t.Cleanup(func() { n.Close() })
	if code, body := callNode(t, n.Handler(), "GET", "/internal/v1/spaces", nil); code != http.StatusOK || strings.TrimSpace(body) != `{"sandbox_ids":[]}` {
		t.Errorf("%d %s", code, body)
	}
}

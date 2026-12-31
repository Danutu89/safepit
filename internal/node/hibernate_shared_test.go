package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot/snaptest"
	"github.com/Danutu89/safepit/internal/store"
)

// lostWorld has a sandbox on a, and b that may take it.
type lostWorld struct {
	movePair
	bucket *snaptest.Bucket
	g      *keyGateway
}

func newLostWorld(t *testing.T) *lostWorld {
	p, b, g, _ := sealedPair(t)
	w := &lostWorld{p, b, g}
	g.give("sb1", "n1")
	createNoted(t, w.a, "sb1")
	return w
}

// round is one of the sleepLoop.
func round(t *testing.T, n keptNode) {
	t.Helper()
	n.shareSleeping(t.Context())
	n.tellSleeps(t.Context())
	n.clearMarked(t.Context())
}

func (w *lostWorld) row(t *testing.T) store.Sandbox {
	t.Helper()
	sb, err := w.g.st.GetSandbox(t.Context(), "sb1")
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

func (w *lostWorld) cutOff(node string, yes bool) {
	w.g.mu.Lock()
	defer w.g.mu.Unlock()
	w.g.cut[node] = yes
}

// take has n take the sandbox from the node of the row, as the gateway does, and
// returns the code of its refusal.
func (w *lostWorld) take(t *testing.T, n keptNode, unreported bool) (code string) {
	t.Helper()
	sb := w.row(t)
	if err := w.g.st.BeginTakeover(t.Context(), "sb1", moveID, sb.NodeID, n.ID(), sb.Sleep, sb.SleepN); err != nil {
		t.Fatal(err)
	}
	w.g.mu.Lock()
	w.g.owner["sb1"] = []string{sb.NodeID, n.ID()}
	w.g.mu.Unlock()
	n.keys.mu.Lock()
	n.keys.silent = time.Time{}
	n.keys.mu.Unlock()
	_, status, body := moveStep[proto.MoveTaken](t, n, "sb1", "take", proto.MoveTake{MoveID: moveID, Sleep: sb.Sleep, N: sb.SleepN, Unreported: unreported})
	if status != http.StatusOK {
		if err := w.g.st.CancelMove(t.Context(), "sb1", moveID); err != nil {
			t.Fatal(err)
		}
		w.g.give("sb1", sb.NodeID)
		settle(t, n, "sb1", false)
		if held := heldIDs(t, n.Node); slices.Contains(held, "sb1") {
			t.Fatalf("refused, and still there: %v", held)
		}
		var e proto.Error
		if err := json.Unmarshal([]byte(body), &e); err != nil || e.Code == "" {
			t.Fatalf("take: %d %s\n%s", status, body, n.log)
		}
		return e.Code
	}
	if code, _ := execOn(t, n, "sb1", "true"); code == http.StatusOK {
		t.Fatal("it runs before the row says so")
	}
	if err := w.g.st.FinishMove(t.Context(), "sb1", moveID); err != nil {
		t.Fatal(err)
	}
	w.g.give("sb1", n.ID())
	if s := settle(t, n, "sb1", true); s.State != proto.StateHibernated {
		t.Fatalf("settled: %+v", s)
	}
	round(t, n)
	return ""
}

func (w *lostWorld) wake(t *testing.T, n keptNode) {
	t.Helper()
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatalf("%v\n%s", err, n.log)
	}
}

// cutAt kills n at a step of f, and does nothing of what would have come after it. It
// returns the directory that the node left.
func cutAt(t *testing.T, n keptNode, step string, f func()) (state string) {
	t.Helper()
	n.records.atStep = func(s string) {
		if s == step && state == "" {
			state = n.killed(t)
			goruntime.Goexit()
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	<-done
	if state == "" {
		t.Fatalf("it never got to %q", step)
	}
	return state
}

// waitKeys waits for what the node deletes in the background.
func waitKeys(t *testing.T, b *snaptest.Bucket, prefix string, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); len(b.Keys(prefix)) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("under %s: %v, want %d", prefix, b.Keys(prefix), n)
		}
	}
}

const sleepsOfOne = "sandboxes/sb1/sleep/"

// A node is wiped, or gone with its disk, and what slept on it wakes on another one,
// with its files, its environment, its policy and the CA that it trusts.
func TestSleepOutlivesItsNode(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	ca := string(w.a.entry(t, "sb1").proxy.CACertPEM())
	if sb := w.row(t); sb.Sleep == "" || len(w.bucket.Keys(sleepsOfOne)) != 1 || !strings.HasSuffix(w.bucket.Keys(sleepsOfOne)[0], sb.Sleep) {
		t.Fatalf("the row has %q, the bucket %v", sb.Sleep, w.bucket.Keys(sleepsOfOne))
	}
	if held := w.bucket.Holding(testEnvSecret); len(held) != 0 {
		t.Fatalf("the environment is readable in %v", held)
	}
	w.a.killed(t)
	os.RemoveAll(w.a.disk.state)

	if code := w.take(t, w.b, false); code != "" {
		t.Fatal(code)
	}
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "kept")
	e := w.b.entry(t, "sb1")
	if e.spec.Env["SECRET"] != testEnvSecret || string(e.proxy.CACertPEM()) != ca || e.policy == nil {
		t.Errorf("env %v, same CA: %t, policy %v", e.spec.Env, string(e.proxy.CACertPEM()) == ca, e.policy)
	}
	if sb := w.row(t); sb.NodeID != "n2" || sb.Sleep != "" {
		t.Errorf("the row while it runs: %+v", sb)
	}
	waitKeys(t, w.bucket, sleepsOfOne, 0)

	// It goes on as any other there.
	if _, out := execOn(t, w.b, "sb1", "echo newer > $HOME/note"); out != "" {
		t.Fatal(out)
	}
	putToSleep(t, w.b, "sb1")
	round(t, w.b)
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "newer")
	if err := w.b.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	waitKeys(t, w.bucket, "", 0)
}

// The node is not dead but cut off from the gateways, while it still reaches the
// bucket. Whatever it does meanwhile, and once it is back, breaks nothing of the new
// node's.
func TestNodeThatWasCutOff(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	before := w.a.killed(t) // the same, but for a process that starts from it later
	w.a.rt.stateMu.Lock()
	w.a.rt.killed = false
	w.a.rt.stateMu.Unlock()
	w.cutOff("n1", true)
	if code := w.take(t, w.b, false); code != "" {
		t.Fatal(code)
	}

	was := w.bucket.Copy()
	same := func(what string) {
		t.Helper()
		now := w.bucket.Copy()
		for key, b := range was {
			if string(now[key]) != string(b) {
				t.Fatalf("%s: %s changed, or is gone", what, key)
			}
		}
	}
	for what, do := range map[string]func() error{
		"a wake":         func() error { _, err := w.a.Resume(t.Context(), "sb1"); return err },
		"a delete":       func() error { return w.a.Destroy(t.Context(), "sb1") },
		"an idle delete": func() error { return w.a.ExpireIdle(t.Context(), "sb1", time.Nanosecond) },
	} {
		if err := do(); !errors.Is(err, errNobodySays) {
			t.Fatalf("%s while no gateway answers: %v", what, err)
		}
	}
	same("what it tried")
	// A change of its policy that was on its way writes a record of its own.
	if err := w.a.SetEgress("sb1", proto.EgressPolicy{}); err != nil {
		t.Fatal(err)
	}
	round(t, w.a)
	same("a change")
	w.wake(t, w.b)
	execOn(t, w.b, "sb1", "echo newer > $HOME/note")
	putToSleep(t, w.b, "sb1")
	round(t, w.b)
	was = w.bucket.Copy()
	last := w.row(t).Sleep

	// It is back: it hears that the sandbox isn't its own.
	w.cutOff("n1", false)
	round(t, w.a)
	if held := heldIDs(t, w.a.Node); len(held) != 0 {
		t.Fatalf("it still has %v\n%s", held, w.a.log)
	}
	if _, err := os.Stat(w.a.keyPath("sb1")); !os.IsNotExist(err) {
		t.Errorf("it still has the key: %v", err)
	}
	if code, body := execOn(t, w.a, "sb1", "true"); code != http.StatusServiceUnavailable || !strings.Contains(body, `"moving"`) {
		t.Errorf("a request that was on its way here: %d %s", code, body)
	}
	same("its return")

	// Or it was started again from what it had, and wakes the sandbox first thing.
	again := startSealed(t, "n1", before, w.a.rt.m, w.bucket, w.g)
	if _, err := again.Resume(t.Context(), "sb1"); !errors.Is(err, errMoving) {
		t.Fatalf("the wake of a sandbox that is another node's: %v", err)
	}
	if held := heldIDs(t, again.Node); len(held) != 0 {
		t.Fatalf("it still has %v", held)
	}
	same("its restart")
	if sb := w.row(t); sb.Sleep != last || sb.NodeID != "n2" {
		t.Fatalf("the row: %+v", sb)
	}
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "newer")
}

// A start deletes the snapshots that it finds half written. One that another node
// has by now stays.
func TestStartLeavesTheSnapshotsOfOthers(t *testing.T) {
	for _, taken := range []bool{true, false} {
		t.Run(fmt.Sprintf("taken: %t", taken), func(t *testing.T) {
			w := newLostWorld(t)
			putToSleep(t, w.a, "sb1")
			round(t, w.a)
			state := w.a.killed(t)
			// As a crash in the middle of its next sleep leaves it.
			dir := state + "/" + recordsDirName + "/sb1"
			if err := os.Rename(dir+recordSuffix, dir+staleSuffix); err != nil {
				t.Fatal(err)
			}
			if taken {
				if code := w.take(t, w.b, false); code != "" {
					t.Fatal(code)
				}
			}
			was := w.bucket.Keys("sandboxes/sb1/")
			w.cutOff("n1", true)
			next := startSealed(t, "n1", state, w.a.rt.m, w.bucket, w.g)
			next.clearMarked(t.Context())
			if got := w.bucket.Keys("sandboxes/sb1/"); !slices.Equal(got, was) {
				t.Fatalf("deleted before a gateway answered: %v left of %v", got, was)
			}
			w.cutOff("n1", false)
			next.clearMarked(t.Context())
			if _, err := os.Stat(dir + staleSuffix); !os.IsNotExist(err) {
				t.Errorf("the mark: %v", err)
			}
			if !taken {
				waitKeys(t, w.bucket, "sandboxes/sb1/", 0)
				return
			}
			if got := w.bucket.Keys("sandboxes/sb1/"); !slices.Equal(got, was) {
				t.Fatalf("%v left of %v", got, was)
			}
			w.wake(t, w.b)
			noteIs(t, w.b, "sb1", "kept")
		})
	}
}

// The node is lost at any step of a wake. Once the guest may have run, nobody gets
// the sandbox as it was before, whatever the operator accepts.
func TestNodeLostDuringAWake(t *testing.T) {
	ran := map[string]bool{"sleep cleared": true, "awake": true}
	for _, step := range []string{"before", "sleep cleared", "awake"} {
		t.Run(step, func(t *testing.T) {
			w := newLostWorld(t)
			putToSleep(t, w.a, "sb1")
			round(t, w.a)
			var state string
			switch step {
			case "before":
				state = w.a.killed(t)
			case "awake":
				w.wake(t, w.a)
				execOn(t, w.a, "sb1", "echo newer > $HOME/note")
				state = w.a.killed(t)
			default:
				state = cutAt(t, w.a, step, func() { _, _ = w.a.Resume(t.Context(), "sb1") })
			}
			if !ran[step] {
				if code := w.take(t, w.b, false); code != "" {
					t.Fatal(code)
				}
				w.wake(t, w.b)
				noteIs(t, w.b, "sb1", "kept")
				return
			}
			for _, accept := range []bool{false, true} {
				if code := w.take(t, w.b, accept); code != proto.CodeSleepMissing {
					t.Fatalf("taken after it ran, or: %q (accept: %t)", code, accept)
				}
			}
			if step == "sleep cleared" {
				// It did not run in fact, and the next start of its own node knows that.
				next := startSealed(t, "n1", state, w.a.rt.m, w.bucket, w.g)
				round(t, next)
				if w.row(t).Sleep == "" {
					t.Fatalf("the row doesn't know that it sleeps\n%s", next.log)
				}
				next.killed(t)
				if code := w.take(t, w.b, false); code != "" {
					t.Fatal(code)
				}
				w.wake(t, w.b)
				noteIs(t, w.b, "sb1", "kept")
			}
		})
	}
}

// The node is lost at any step on the way to sleep: the sandbox is taken as it was
// last, or not at all.
func TestNodeLostOnTheWayToSleep(t *testing.T) {
	for step, want := range map[string]struct{ first, accepted string }{
		"marked":                           {proto.CodeSleepMissing, proto.CodeSleepMissing},
		"snapshot on disk":                 {proto.CodeSleepMissing, proto.CodeSleepMissing},
		"record in the bucket":             {proto.CodeSleepUnreported, ""},
		"record written, mark still there": {proto.CodeSleepUnreported, ""},
		"sleep told":                       {"", ""},
	} {
		for _, slept := range []bool{false, true} { // before this
			t.Run(fmt.Sprintf("%s, slept before: %t", step, slept), func(t *testing.T) {
				w := newLostWorld(t)
				if slept {
					putToSleep(t, w.a, "sb1")
					round(t, w.a)
					w.wake(t, w.a)
				}
				execOn(t, w.a, "sb1", "echo newer > $HOME/note")
				state := cutAt(t, w.a, step, func() { putToSleep(t, w.a, "sb1"); round(t, w.a) })
				code := w.take(t, w.b, false)
				if code != want.first {
					t.Fatalf("%q, want %q", code, want.first)
				}
				if code != "" {
					if code := w.take(t, w.b, true); code != want.accepted {
						t.Fatalf("accepted: %q, want %q", code, want.accepted)
					}
				}
				if want.accepted == "" {
					w.wake(t, w.b)
					noteIs(t, w.b, "sb1", "newer")
				}
				// The node comes back, and changes nothing of that.
				next := startSealed(t, "n1", state, w.a.rt.m, w.bucket, w.g)
				round(t, next)
				if want.accepted != "" {
					return
				}
				if held := heldIDs(t, next.Node); len(held) != 0 {
					t.Fatalf("both have it: %v", held)
				}
				putToSleep(t, w.b, "sb1")
				round(t, w.b)
				w.wake(t, w.b)
				noteIs(t, w.b, "sb1", "newer")
			})
		}
	}
}

// No gateway answers: a sandbox falls asleep, but does not wake, and it does once one
// answers.
func TestNoWakeWithoutAGateway(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	w.g.set("away")
	resume := func() (int, string) {
		return callNode(t, w.a.Handler(), "POST", "/internal/v1/sandboxes/sb1/resume", nil)
	}
	if code, body := resume(); code != http.StatusServiceUnavailable || !strings.Contains(body, "try again") {
		t.Fatalf("%d %s", code, body)
	}
	if st := w.a.entry(t, "sb1").state.get(); st != proto.StateHibernated {
		t.Fatalf("it is %s", st)
	}
	w.g.set("")
	if code, body := resume(); code != http.StatusOK {
		t.Fatal(code, body)
	}
	noteIs(t, w.a, "sb1", "kept")
	if sb := w.row(t); sb.Sleep != "" {
		t.Errorf("the row still has %q", sb.Sleep)
	}
}

// The answer to a clear is lost, and it is asked again: the numbers go on.
func TestClearedTwice(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	// The row is ahead of the clock of this node, as after a move from one whose
	// clock is ahead.
	ahead := time.Now().Add(time.Hour).UnixMicro()
	if is, _, err := w.g.st.SetSleep(t.Context(), "n1", "sb1", w.row(t).Sleep, ahead); err != nil || is != store.SleepSet {
		t.Fatal(is, err)
	}
	w.wake(t, w.a)
	if sb := w.row(t); sb.Sleep != "" || sb.SleepN != ahead+1 {
		t.Fatalf("the row: %q %d, want number %d", sb.Sleep, sb.SleepN, ahead+1)
	}
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	if sb := w.row(t); sb.Sleep == "" || sb.SleepN <= ahead+1 {
		t.Fatalf("the row: %q %d", sb.Sleep, sb.SleepN)
	}
}

// The bucket's records are what this node can't write: a sandbox falls asleep all the
// same, and gets one later. A change to one that sleeps is refused, because another
// node would not know of it.
func TestBucketThatTakesNoRecords(t *testing.T) {
	w := newLostWorld(t)
	refuse := true
	w.bucket.Before(func(method, key string) bool {
		return !refuse || method != http.MethodPut || !strings.HasPrefix(key, sleepsOfOne)
	})
	if !putToSleep(t, w.a, "sb1") {
		t.Fatal(w.a.log)
	}
	round(t, w.a)
	if sb := w.row(t); sb.Sleep != "" {
		t.Fatalf("the row has %q", sb.Sleep)
	}
	refuse = false
	w.a.entry(t, "sb1").nap.after = time.Time{}
	round(t, w.a)
	first := w.row(t).Sleep
	if first == "" {
		t.Fatalf("no record: %s", w.a.log)
	}

	refuse = true
	policy := proto.EgressPolicy{AllowDomains: []string{"example.com"}}
	if err := w.a.SetEgress("sb1", policy); err == nil {
		t.Fatal("changed, and the bucket has the policy before")
	}
	if p := w.a.entry(t, "sb1").policy; slices.Contains(p.AllowDomains, "example.com") {
		t.Fatalf("an error, and still changed: %+v", p)
	}
	refuse = false
	if err := w.a.SetEgress("sb1", policy); err != nil {
		t.Fatal(err)
	}
	// Until the gateway knows of it, nobody gets the sandbox with the old policy.
	w.a.killed(t)
	if code := w.take(t, w.b, false); code != proto.CodeSleepUnreported {
		t.Fatalf("%q", code)
	}
	if code := w.take(t, w.b, true); code != "" {
		t.Fatal(code)
	}
	if p := w.b.entry(t, "sb1").policy; !slices.Contains(p.AllowDomains, "example.com") {
		t.Fatalf("taken with the policy before: %+v", p)
	}
	waitKeys(t, w.bucket, sleepsOfOne, 1)
}

// Who can write to the bucket can put a record there, but not one that anybody takes,
// nor one that hides what counts.
func TestForgedRecords(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	w.a.killed(t)
	real := w.bucket.Keys(sleepsOfOne)[0]
	at, _, _ := parseSleepKey("sb1", real)
	w.bucket.Put(sleepKey("sb1", at+int64(time.Hour), "forged"), []byte("nothing"))
	w.bucket.Put(sleepKey("sb1", at+int64(2*time.Hour), "copied"), w.bucket.Get(real)) // under another name
	w.bucket.Put(sleepsOfOne+"rubbish", nil)
	if code := w.take(t, w.b, false); code != "" {
		t.Fatal(code)
	}
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "kept")
	if !strings.Contains(w.b.log.String(), "not one of this sandbox") {
		t.Error("nothing about it in the log")
	}
}

// A database that comes back from a backup has a sleep that ended since. The bucket
// has another one: only a person can say that it is the last.
func TestDatabaseFromABackup(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	old := w.row(t)
	w.wake(t, w.a)
	waitKeys(t, w.bucket, sleepsOfOne, 0)
	execOn(t, w.a, "sb1", "echo newer > $HOME/note")

	back := func() {
		w.g.mu.Lock()
		defer w.g.mu.Unlock()
		w.g.st = store.NewMemory()
		_ = w.g.st.CreateSandbox(t.Context(), store.Sandbox{ID: "sb1", OwnerID: "o", NodeID: "n1", State: proto.StateHibernated})
		if _, _, err := w.g.st.SetSleep(t.Context(), "n1", "sb1", old.Sleep, old.SleepN); err != nil {
			t.Error(err)
		}
	}
	back()
	for _, accept := range []bool{false, true} {
		if code := w.take(t, w.b, accept); code != proto.CodeSleepMissing {
			t.Fatalf("while it runs: %q", code)
		}
	}
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	newest := w.row(t).Sleep
	back()
	round(t, w.a)
	if got := w.row(t).Sleep; got != old.Sleep {
		t.Fatalf("the row has %q", got)
	}
	// A node that is there says it again once the gateway has it register.
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.Write([]byte(`{"node_token":"new"}`)) }))
	defer srv.Close()
	if _, err := w.a.Register(t.Context(), JoinConfig{GatewayURL: srv.URL, JoinToken: "j"}); err != nil {
		t.Fatal(err)
	}
	round(t, w.a)
	if got := w.row(t).Sleep; got != newest {
		t.Fatalf("the row has %q, want %q", got, newest)
	}
	back()
	w.a.killed(t)
	if code := w.take(t, w.b, false); code != proto.CodeSleepUnreported {
		t.Fatalf("%q", code)
	}
	if code := w.take(t, w.b, true); code != "" {
		t.Fatal(code)
	}
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "newer")
}

// One that moved in its sleep, and one that slept before its node kept records in
// the bucket, can be taken too, once their node has said so.
func TestSleepAfterAMove(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	for _, key := range w.bucket.Keys(sleepsOfOne) { // as it slept before this version
		if err := w.a.cfg.Snapshots.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	w.a.entry(t, "sb1").nap = nap{}
	round(t, w.a)
	if w.row(t).Sleep == "" {
		t.Fatalf("no record: %s", w.a.log)
	}

	w.offer(t, "sb1")
	b := w.out(t, "sb1")
	if err := w.g.st.BeginMove(t.Context(), "sb1", moveID, "n1", "n2"); err != nil {
		t.Fatal(err)
	}
	w.g.mu.Lock()
	w.g.owner["sb1"] = []string{"n1", "n2"}
	w.g.mu.Unlock()
	mustStep[struct{}](t, w.b, "sb1", "in", arrival(b))
	round(t, w.a) // a report in the middle of it changes nothing
	round(t, w.b)
	if err := w.g.st.FinishMove(t.Context(), "sb1", moveID); err != nil {
		t.Fatal(err)
	}
	w.g.give("sb1", "n2")
	settle(t, w.b, "sb1", true)
	settle(t, w.a, "sb1", false)
	round(t, w.b)

	// Then its new node is lost.
	w.b.killed(t)
	third := startSealed(t, "n3", t.TempDir(), newKeptMachine(t), w.bucket, w.g)
	if code := w.take(t, third, false); code != "" {
		t.Fatal(code)
	}
	w.wake(t, third)
	noteIs(t, third, "sb1", "kept")
}

// A gateway from before this can give nobody the sandbox, but a newer one beside it
// could: the record goes before the guest runs.
func TestWakeWithAnOlderGateway(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	w.g.set("old")
	keep := true
	w.bucket.Before(func(method, key string) bool {
		return !keep || method != http.MethodDelete || !strings.HasPrefix(key, sleepsOfOne)
	})
	if _, err := w.a.Resume(t.Context(), "sb1"); !errors.Is(err, errNobodySays) {
		t.Fatalf("it wakes while its record is still there: %v", err)
	}
	keep = false
	w.wake(t, w.a)
	if left := w.bucket.Keys(sleepsOfOne); len(left) != 0 {
		t.Fatalf("it runs, and the bucket has %v", left)
	}
}

// Many reports in one call, and none more often than there is something to say.
func TestReportsOfManySleeps(t *testing.T) {
	w := newLostWorld(t)
	want := map[string]bool{}
	for i := range proto.MaxSleeps + 5 {
		id := fmt.Sprintf("many%d", i)
		w.g.give(id, "n1")
		e := w.a.newEntry(id, nil)
		e.nap = nap{id: "r" + id, at: 1, tell: true}
		w.a.mu.Lock()
		w.a.sbx[id] = e
		w.a.mu.Unlock()
		want[id] = true
	}
	w.a.tellSleeps(t.Context())
	w.a.tellSleeps(t.Context())
	if n := w.g.told["n1"]; n != 2 {
		t.Errorf("%d calls", n)
	}
	for id := range want {
		if sb, err := w.g.st.GetSandbox(t.Context(), id); err != nil || sb.Sleep != "r"+id {
			t.Fatalf("%s: %+v %v", id, sb, err)
		}
	}
	w.a.mu.Lock()
	maps.DeleteFunc(w.a.sbx, func(id string, _ *entry) bool { return want[id] })
	w.a.mu.Unlock()
}

// The loop does all of that by itself.
func TestSleepLoop(t *testing.T) {
	old := sleepsEvery
	sleepsEvery = 5 * time.Millisecond
	defer func() { sleepsEvery = old }()
	w := newLostWorld(t)
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); w.a.sleepLoop(ctx) }()
	defer func() { stop(); <-ended }()
	for range 3 {
		putToSleep(t, w.a, "sb1")
		for end := time.Now().Add(5 * time.Second); w.row(t).Sleep == ""; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("the row doesn't know\n%s", w.a.log)
			}
		}
		w.wake(t, w.a)
		noteIs(t, w.a, "sb1", "kept")
		if sb := w.row(t); sb.Sleep != "" {
			t.Fatalf("it runs, and the row has %q", sb.Sleep)
		}
	}
	waitKeys(t, w.bucket, sleepsOfOne, 0)
}

// How often a sandbox is told to be forgotten makes no difference.
func TestMoveForget(t *testing.T) {
	w := newLostWorld(t)
	was := len(w.bucket.Keys(""))
	for range 2 {
		mustStep[struct{}](t, w.a, "sb1", "forget", proto.MoveForget{})
	}
	if held, alive := heldIDs(t, w.a.Node), w.a.rt.m.alive(); len(held) != 0 || len(alive) != 0 {
		t.Fatalf("held %v, running %v", held, alive)
	}
	if len(w.bucket.Keys("")) != was {
		t.Error("the bucket changed")
	}
	if held := heldIDs(t, w.a.restart(t).Node); len(held) != 0 {
		t.Fatalf("the next process has %v", held)
	}
}

// A wake that finds no room asks nobody to clear the sleep: another node can still
// take the sandbox. And one that was taken needs room like any other.
func TestNoRoomToWakeKeepsTheSleep(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	was, told := w.row(t), w.g.told["n1"]
	small := func(n keptNode) {
		n.cfg.Resources = gibForAll
		onMachine(n.rt.bindRuntime, 1<<10, 1) // all of it is kept for the node
	}
	full := func(n keptNode) {
		t.Helper()
		if _, err := n.Resume(t.Context(), "sb1"); !errors.Is(err, errNoRoomToWake) {
			t.Fatalf("%s: %v", n.ID(), err)
		}
	}
	small(w.a)
	full(w.a)
	if sb := w.row(t); sb.Sleep != was.Sleep || sb.SleepN != was.SleepN || w.g.told["n1"] != told || len(w.bucket.Keys(sleepsOfOne)) != 1 {
		t.Fatalf("the row has %+v, it had %+v; the bucket %v", sb, was, w.bucket.Keys(sleepsOfOne))
	}
	w.a.killed(t)
	small(w.b)
	if code := w.take(t, w.b, false); code != "" {
		t.Fatal(code)
	}
	full(w.b)
	if sb := w.row(t); sb.NodeID != "n2" || sb.Sleep == "" {
		t.Fatalf("%+v", sb)
	}
	onMachine(w.b.rt.bindRuntime, 64<<10, 8)
	w.wake(t, w.b)
	noteIs(t, w.b, "sb1", "kept")
}

// An older version ran in between: it neither cleared the sleep that the row has, nor
// said of the one after it. The first wake makes up for that.
func TestSleepOfAnOlderVersion(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	e := w.a.entry(t, "sb1")
	r, err := w.a.recordOf(e, e.policy, e.spec)
	if err != nil || r.Sleep != "" {
		t.Fatal(r, err)
	}
	if err := w.a.records.save("sb1", r); err != nil {
		t.Fatal(err)
	}
	again := startSealed(t, "n1", w.a.killed(t), w.a.rt.m, w.bucket, w.g)
	w.wake(t, again)
	if sb := w.row(t); sb.Sleep != "" {
		t.Fatalf("it runs, and the row has %q", sb.Sleep)
	}
	noteIs(t, again, "sb1", "kept")
}

// A version that doesn't know that a sleep has to be cleared must not wake it.
func TestSleepIsRequired(t *testing.T) {
	w := newLostWorld(t)
	putToSleep(t, w.a, "sb1")
	round(t, w.a)
	state := w.a.killed(t)
	withRequired(t, nil, func() {
		older := startSealed(t, "n1", state, w.a.rt.m, w.bucket, w.g)
		if _, err := older.Resume(t.Context(), "sb1"); err == nil {
			t.Fatal("it runs, and the row still has its sleep")
		}
	})
}

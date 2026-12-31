package storetest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func ownNode(id, owner string) store.Node {
	return store.Node{ID: id, OwnerID: owner, Runtime: "local", TokenHash: "h-" + id, State: "ready", LastHeartbeat: us(time.Now())}
}

// refused wants what the store says about the node of somebody else. In a
// database it is a trigger that says so.
func refused(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), store.ErrNodeOfAnother.Error()) {
		t.Errorf("%s on the node of another owner: %v", what, err)
	}
}

// testOwnNodes: nothing of an owner gets to a node of another one, whoever
// writes it, and a node stays whose it is.
func testOwnNodes(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs := ownersReady(t, st)
	must(t, st.UpsertNode(ctx, ownNode("mine", "a")))
	if n, err := st.GetNode(ctx, "mine"); err != nil || n.OwnerID != "a" {
		t.Fatalf("%+v %v", n, err)
	}

	on := func(id, owner, node string) store.Sandbox {
		sb := ownedSandbox(id, owner)
		sb.NodeID = node
		return sb
	}
	must(t, st.CreateSandbox(ctx, on("a1", "a", "mine")))
	must(t, qs.CreateSandboxWithQuota(ctx, on("a2", "a", "mine"), store.Quota{}))
	must(t, st.CreateSandbox(ctx, on("a3", "a", "n1")))
	must(t, st.CreateSandbox(ctx, on("b1", "b", "n1")))
	refused(t, "a create", st.CreateSandbox(ctx, on("b2", "b", "mine")))
	refused(t, "a create with a quota", qs.CreateSandboxWithQuota(ctx, on("b2", "b", "mine"), store.Quota{}))
	refused(t, "one of several", qs.CreateSandboxesWithQuota(ctx, []store.Sandbox{on("b2", "b", "n1"), on("b3", "b", "mine")}, store.Quota{}))
	refused(t, "a move", st.UpdateSandbox(ctx, on("b1", "b", "mine")))
	refused(t, "another owner", st.UpdateSandbox(ctx, on("a1", "b", "mine")))
	for _, id := range []string{"b2", "b3"} {
		if _, err := st.GetSandbox(ctx, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s is there: %v", id, err)
		}
	}
	paused := on("a1", "a", "mine")
	paused.State = "paused"
	must(t, st.UpdateSandbox(ctx, paused))

	must(t, st.CreateSnapshot(ctx, store.Snapshot{ID: "sa", OwnerID: "a", Name: "s", NodeID: "mine", State: "creating"}, 0))
	refused(t, "a snapshot", st.CreateSnapshot(ctx, store.Snapshot{ID: "sb", OwnerID: "b", Name: "s", NodeID: "mine", State: "creating"}, 0))

	// The queue gives a sandbox its node later.
	q := st.(store.QueueStore)
	waits := on("b4", "b", "")
	waits.State = store.StateQueued
	if ok, err := q.EnqueueSandbox(ctx, store.QueuedSandbox{Sandbox: waits, ExpiresAt: time.Now().Add(time.Hour)}, store.Quota{Owner: 1}); err != nil || !ok {
		t.Fatalf("queued: %v %v", ok, err)
	}
	now := time.Now()
	_, err := q.ClaimQueued(ctx, "b4", "claim", now, now.Add(time.Minute))
	must(t, err)
	refused(t, "a sandbox from the queue", q.PlaceQueued(ctx, "claim", on("b4", "b", "mine"), store.Quota{}))

	// Nobody takes a node over, not even the server.
	for _, owner := range []string{"", "b"} {
		if err := st.UpsertNode(ctx, ownNode("mine", owner)); !errors.Is(err, store.ErrConflict) {
			t.Errorf("the node of a for %q: %v", owner, err)
		}
	}
	if err := st.UpsertNode(ctx, ownNode("n1", "a")); !errors.Is(err, store.ErrConflict) {
		t.Errorf("a node of the server for a: %v", err)
	}
	read, err := st.GetNode(ctx, "mine")
	must(t, err)
	next := read
	next.OwnerID = "b"
	if wrote, err := st.(store.NodeHeartbeatStore).UpsertNodeIfNotRevoked(ctx, next, read); err != nil || wrote {
		t.Errorf("a heartbeat for another owner: %v %v", wrote, err)
	}
	must(t, st.(store.NodeTokenStore).RevokeNodeToken(ctx, "mine", now))
	if err := st.UpsertNode(ctx, ownNode("mine", "")); !errors.Is(err, store.ErrConflict) {
		t.Errorf("a revoked node: %v", err)
	}
	if n, err := st.GetNode(ctx, "mine"); err != nil || n.OwnerID != "a" || n.State != "revoked" {
		t.Errorf("%+v %v", n, err)
	}
}

// testJoinOwnNode: the use of the token and the node are one step, within
// max_nodes, however many join at once.
func testJoinOwnNode(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now, js := t.Context(), us(time.Now()), st.(store.JoinTokenStore)
	ownersReady(t, st)
	hash := store.HashJoinToken(store.OwnJoinTokenPrefix + "x")
	if hash == store.HashKey(store.OwnJoinTokenPrefix+"x") {
		t.Fatal("an older server would find it")
	}
	must(t, js.CreateJoinToken(ctx, store.JoinToken{ID: "jt", OwnerID: "a", TokenHash: hash, CreatedAt: now, MaxUses: 10}))
	uses := func(want int) {
		t.Helper()
		if tok, err := js.GetJoinToken(ctx, "jt"); err != nil || tok.Uses != want || tok.OwnerID != "a" {
			t.Fatalf("%+v %v, want %d uses", tok, err, want)
		}
	}
	if l, err := js.ListJoinTokens(ctx); err != nil || len(l) != 1 || l[0].OwnerID != "a" {
		t.Fatalf("%+v %v", l, err)
	}
	max := func(n int) {
		t.Helper()
		_, err := st.(store.OwnerStore).SetOwner(ctx, "a", store.OwnerChange{Limits: &store.OwnerLimits{MaxNodes: limit(n)}})
		must(t, err)
	}
	must(t, js.JoinOwnNode(ctx, hash, now, ownNode("m1", "a"))) // no limit
	uses(1)
	max(0)
	if le := wantLimit(t, js.JoinOwnNode(ctx, hash, now, ownNode("m2", "a")), store.LimitNodes); le.Max != 0 || le.Used != 1 {
		t.Fatalf("%+v", le)
	}
	max(1)
	must(t, js.JoinOwnNode(ctx, hash, now, ownNode("m1", "a"))) // again: it is one of them
	uses(2)
	wantLimit(t, js.JoinOwnNode(ctx, hash, now, ownNode("m2", "a")), store.LimitNodes)
	must(t, st.(store.NodeTokenStore).RevokeNodeToken(ctx, "m1", now))
	must(t, js.JoinOwnNode(ctx, hash, now, ownNode("m2", "a"))) // a revoked one doesn't count
	wantLimit(t, js.JoinOwnNode(ctx, hash, now, ownNode("m1", "a")), store.LimitNodes)
	uses(3)

	for what, c := range map[string]struct {
		hash string
		node store.Node
		want error
	}{
		"an unknown token":              {"nope", ownNode("m2", "a"), store.ErrJoinTokenInvalid},
		"the token of somebody else":    {hash, ownNode("m3", "b"), store.ErrJoinTokenInvalid},
		"a node that is for everybody":  {hash, ownNode("n1", "a"), store.ErrConflict},
		"the same, after a longer look": {hash, ownNode("n2", "a"), store.ErrConflict},
	} {
		max(5)
		if err := js.JoinOwnNode(ctx, c.hash, now, c.node); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	uses(3)

	max(3)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = js.JoinOwnNode(ctx, hash, now, ownNode(fmt.Sprintf("r%d", i), "a"))
		}()
	}
	wg.Wait()
	joined := 0
	for _, err := range errs {
		if err == nil {
			joined++
		} else {
			wantLimit(t, err, store.LimitNodes)
		}
	}
	if joined != 2 { // m2 is there
		t.Errorf("%d joined, want 2: %v", joined, errs)
	}
	uses(5)
}

// testOwnNodeUsage: what ran on a node of its owner is apart from the rest, and
// such a node counts only for its own sandboxes.
func testOwnNodeUsage(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, us := t.Context(), st.(store.UsageStore)
	ownersReady(t, st)
	must(t, st.UpsertNode(ctx, ownNode("mine", "a")))
	hour := time.Now().UTC().Truncate(time.Hour)
	add := func(id, owner, node string) {
		t.Helper()
		sb := ownedSandbox(id, owner)
		sb.NodeID, sb.DiskMiB = node, 1000
		must(t, st.CreateSandbox(ctx, sb))
	}
	add("s1", "a", "n1")
	add("s2", "a", "mine")
	add("s3", "b", "n1")
	own := store.UsageSource{Name: "mine/", OwnNode: "mine"}
	must(t, us.AddUsage(ctx, store.UsageSource{Name: "n1/x"}, []store.UsageTotal{total("s1", hour, 1000)}, hour))
	must(t, us.AddUsage(ctx, own, []store.UsageTotal{total("s1", hour, 70), total("s2", hour, 50), total("s3", hour, 90), total("no", hour, 1)}, hour))

	q := store.UsageQuery{From: hour, To: hour.Add(3 * time.Hour), Now: hour.Add(10 * time.Hour)}
	l := sums(t, us, q)
	if len(l) != 3 || l[0].OwnerID != "a" || l[0].OwnNode || l[0].ActiveMs != 1000 || l[1].OwnerID != "a" || !l[1].OwnNode || l[1].ActiveMs != 50 ||
		l[2].OwnerID != "b" || l[2].OwnNode || l[2].ActiveMs != 0 {
		t.Fatalf("%+v", l)
	}
	for _, it := range l {
		if it.DiskMiBSec < 1000*3600*2-1000 || it.DiskMiBSec > 1000*3600*3 {
			t.Errorf("a disk each, of one side: %+v", it)
		}
	}
	for _, q := range []store.UsageQuery{q, {BySandbox: true}, {Per: time.Hour}, {Per: time.Hour, BySandbox: true}, {Per: 24 * time.Hour, Owner: "a"}} {
		q.From, q.To, q.Now = hour.Truncate(24*time.Hour), hour.Truncate(24*time.Hour).Add(48*time.Hour), hour.Add(10*time.Hour)
		whole, paged := sums(t, us, q), []store.UsageItem{}
		for q.Limit = 1; ; {
			page := sums(t, us, q)
			if len(page) == 0 {
				break
			}
			paged = append(paged, page...)
			q.After = &page[len(page)-1]
		}
		if !slices.Equal(whole, paged) || len(whole) < 2 {
			t.Errorf("%+v:\n%+v\nin pages\n%+v", q, whole, paged)
		}
	}

	// Each size is a row, and such a node can say any.
	var many []store.UsageTotal
	for i := range 200 {
		tot := total("s2", hour, 10)
		tot.VCPUs, tot.MemoryMiB = 1, 1+i
		many = append(many, tot)
	}
	for range 2 { // again changes nothing
		for part := range slices.Chunk(many, 50) {
			must(t, us.AddUsage(ctx, own, part, hour))
		}
		if l := sums(t, us, store.UsageQuery{From: q.From, To: q.To, Now: q.Now, SandboxID: "s2"}); len(l) != 1 || l[0].ActiveMs != 50+23*10 {
			t.Fatalf("%+v", l)
		}
	}
	must(t, us.AddUsage(ctx, own, []store.UsageTotal{total("s2", hour, 80)}, hour)) // one that is there grows
	if l := sums(t, us, store.UsageQuery{From: q.From, To: q.To, Now: q.Now, SandboxID: "s2"}); l[0].ActiveMs != 80+23*10 {
		t.Fatalf("%+v", l)
	}
}

// testOwnSandboxLimit: with max_own_sandboxes those on the nodes of the owner
// count apart, without it together with the others, as they did before.
func testOwnSandboxLimit(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs, q := ownersReady(t, st), st.(store.QueueStore)
	must(t, st.UpsertNode(ctx, ownNode("mine", "a")))
	set := func(l store.OwnerLimits) {
		t.Helper()
		_, err := st.SetOwner(ctx, "a", store.OwnerChange{Limits: &l})
		must(t, err)
	}
	flag := store.Quota{Owner: 2}
	create := func(node string, ids ...string) error {
		var sbs []store.Sandbox
		for _, id := range ids {
			sb := ownedSandbox(id, "a")
			sb.NodeID = node
			sbs = append(sbs, sb)
		}
		return qs.CreateSandboxesWithQuota(ctx, sbs, flag)
	}
	full := func(err error, most, used int, own bool) {
		t.Helper()
		var qe *store.QuotaError
		if !errors.As(err, &qe) || qe.Max != most || qe.Used != used || qe.Own != own || qe.Key {
			t.Fatalf("%v %+v, want %d of %d, own %v", err, qe, used, most, own)
		}
	}
	has := func(all, own int) {
		t.Helper()
		u, err := st.UseOfOwner(ctx, "a")
		must(t, err)
		if n, err := st.OwnSandboxes(ctx, "a"); err != nil || n != own || u.Sandboxes != all {
			t.Fatalf("%d, of which %d on its own nodes, %v; want %d and %d", u.Sandboxes, n, err, all, own)
		}
	}

	must(t, create("mine", "o1"))
	must(t, create("n1", "s1"))
	full(create("mine", "o2"), 2, 2, false)
	set(store.OwnerLimits{MaxSandboxes: limit(3)})
	must(t, create("mine", "o2"))
	full(create("n1", "s2"), 3, 3, false)
	has(3, 2)

	set(store.OwnerLimits{MaxSandboxes: limit(3), MaxOwnSandboxes: limit(3)})
	must(t, create("n1", "s2", "s3"))
	full(create("n1", "s4"), 3, 3, false)
	full(create("mine", "o3", "o4"), 3, 2, true) // all or none
	must(t, create("mine", "o3"))
	full(create("mine", "o4"), 3, 3, true)
	has(6, 3)
	set(store.OwnerLimits{MaxSandboxes: limit(3), MaxOwnSandboxes: limit(store.NoLimit)})
	must(t, create("mine", "o4"))
	full(create("n1", "s4"), 3, 3, false)
	set(store.OwnerLimits{MaxOwnSandboxes: limit(0)}) // the limit of the server is for the others
	full(create("mine", "o5"), 0, 4, true)
	full(create("n1", "s4"), 2, 3, false)

	// Who waits for one side doesn't hold up the other one.
	set(store.OwnerLimits{MaxSandboxes: limit(4), MaxOwnSandboxes: limit(4)})
	enqueue := func(id, placement string, own, want bool) {
		t.Helper()
		w := waiting(id, "a", "", time.Now().Add(time.Hour))
		w.Placement = placement
		if ok, err := q.EnqueueSandbox(ctx, w, store.Quota{OnOwn: own}); err != nil || ok != want {
			t.Fatalf("%s waits: %v %v, want %v", id, ok, err, want)
		}
	}
	enqueue("w1", "own", true, true)
	enqueue("w2", "shared", false, false)
	enqueue("w3", "own", true, true)
	enqueue("w4", "", true, true)
	enqueue("w5", "shared", false, true) // w4 may be for either
	l, err := st.ListQueued(ctx, "a")
	must(t, err)
	if len(l) != 4 || l[0].Placement != "own" || l[2].Placement != "" || l[3].Placement != "shared" {
		t.Fatalf("%+v", l)
	}
	now := time.Now()
	_, err = q.ClaimQueued(ctx, "w1", "claim", now, now.Add(time.Minute))
	must(t, err)
	placed := ownedSandbox("w1", "a")
	placed.NodeID = "mine"
	full(q.PlaceQueued(ctx, "claim", placed, store.Quota{}), 4, 4, true)
	must(t, st.DeleteSandbox(ctx, "o1"))
	must(t, q.PlaceQueued(ctx, "claim", placed, store.Quota{}))
	has(7, 4)

	set(store.OwnerLimits{MaxSandboxes: limit(20), MaxOwnSandboxes: limit(10)})
	var wg sync.WaitGroup
	var made [2]atomic.Int32
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := create([]string{"mine", "n1"}[i%2], fmt.Sprint("many", i))
			if err == nil {
				made[i%2].Add(1)
			} else if !errors.Is(err, store.ErrQuotaExceeded) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if made[0].Load() != 6 || made[1].Load() != 10 {
		t.Errorf("%d and %d more at once, want 6 and 10", made[0].Load(), made[1].Load())
	}
}

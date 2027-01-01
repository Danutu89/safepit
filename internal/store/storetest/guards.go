package storetest

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// noon is far from the end of a day, wherever the test runs.
var noon = time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)

func startOne(t *testing.T, st store.Store, id, owner string, at time.Time) error {
	t.Helper()
	return st.(store.SandboxQuotaStore).CreateSandboxWithQuota(t.Context(), ownedSandbox(id, owner), store.Quota{Now: at})
}

func testStarts(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs := ownersReady(t, st)
	set := func(l *proto.StartLimits) {
		t.Helper()
		_, err := st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxStarts: l}})
		must(t, err)
	}
	over := func(err error, name string, used int64, wait time.Duration) {
		t.Helper()
		if le := wantLimit(t, err, name); le.Used != used || le.RetryAfter != wait {
			t.Fatalf("%+v: used %d, wait %s, want %d and %s", le, le.Used, le.RetryAfter, used, wait)
		}
	}
	inUse := func(at time.Time, want proto.StartsInUse) {
		t.Helper()
		if got, err := st.StartsOfOwner(ctx, "o", at); err != nil || got != want {
			t.Fatalf("starts at %s: %+v %v, want %+v", at, got, err, want)
		}
	}
	must(t, startOne(t, st, "before", "o", noon)) // counting begins with the limit
	set(&proto.StartLimits{Minute: limit(2), Hour: limit(3), Day: limit(5)})
	inUse(noon, proto.StartsInUse{})
	must(t, startOne(t, st, "a", "o", noon))
	must(t, startOne(t, st, "b", "o", noon.Add(20*time.Second)))
	over(startOne(t, st, "c", "o", noon.Add(30*time.Second)), store.LimitStartsMinute, 2, 30*time.Second)
	_, err := st.GetSandbox(ctx, "c")
	wantNotFound(t, err)
	must(t, startOne(t, st, "c", "other", noon.Add(30*time.Second))) // is somebody else's
	must(t, startOne(t, st, "d", "o", noon.Add(time.Minute)))
	inUse(noon.Add(time.Minute), proto.StartsInUse{Minute: 2, Hour: 3, Day: 3})
	// Of several limits, the one that takes longest is told.
	over(startOne(t, st, "e", "o", noon.Add(time.Minute)), store.LimitStartsHour, 3, 59*time.Minute)
	must(t, st.DeleteSandbox(ctx, "a")) // gives nothing back
	over(startOne(t, st, "e", "o", noon.Add(30*time.Minute)), store.LimitStartsHour, 3, 30*time.Minute)

	// All of a fork, or none of it.
	two := []store.Sandbox{ownedSandbox("f1", "o"), ownedSandbox("f2", "o")}
	at := noon.Add(time.Hour)
	over(qs.CreateSandboxesWithQuota(ctx, two, store.Quota{Now: at}), store.LimitStartsHour, 2, 20*time.Second)
	must(t, qs.CreateSandboxesWithQuota(ctx, two, store.Quota{Now: at.Add(20 * time.Second)}))
	three := []store.Sandbox{ownedSandbox("g1", "o"), ownedSandbox("g2", "o"), ownedSandbox("g3", "o")}
	over(qs.CreateSandboxesWithQuota(ctx, three, store.Quota{Now: noon.Add(20 * time.Hour)}), store.LimitStartsMinute, 0, 0) // never
	over(startOne(t, st, "g", "o", noon.Add(6*time.Hour)), store.LimitStartsDay, 5, 6*time.Hour)

	// What never ran is taken back.
	must(t, st.ForgetStarts(ctx, "f1", "f2", "nobody"))
	inUse(at.Add(30*time.Second), proto.StartsInUse{Hour: 1, Day: 3})
	inUse(noon.Add(12*time.Hour), proto.StartsInUse{})
	must(t, startOne(t, st, "g", "o", noon.Add(12*time.Hour)))
	set(&proto.StartLimits{Day: limit(0)})
	over(startOne(t, st, "h", "o", noon.Add(13*time.Hour)), store.LimitStartsDay, 1, 0)
	set(&proto.StartLimits{Day: limit(-1)})
	must(t, startOne(t, st, "h", "o", noon.Add(13*time.Hour)))
	set(nil)
	must(t, startOne(t, st, "i", "o", noon.Add(13*time.Hour)))
	inUse(noon.Add(13*time.Hour+time.Minute), proto.StartsInUse{Hour: 1, Day: 2})
}

// Replicas together start no more than there may be.
func testStartsConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ownersReady(t, st)
	_, err := st.SetOwner(t.Context(), "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxStarts: &proto.StartLimits{Hour: limit(5)}}})
	must(t, err)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := startOne(t, st, fmt.Sprint("s", i), "o", noon)
			if err == nil {
				ok.Add(1)
			} else if le := (*store.LimitError)(nil); !errors.As(err, &le) {
				t.Error(err)
			}
		}()
	}
	if wg.Wait(); ok.Load() != 5 {
		t.Fatalf("%d started, of 5", ok.Load())
	}
}

// One that waits for a start stays in the queue, and counts when it starts.
func testQueuedStarts(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	set := func(ch store.OwnerChange) {
		t.Helper()
		_, err := st.SetOwner(ctx, "o", ch)
		must(t, err)
	}
	set(store.OwnerChange{Limits: &store.OwnerLimits{MaxStarts: &proto.StartLimits{Minute: limit(1)}}})
	must(t, startOne(t, st, "a", "o", noon))
	if ok, err := st.EnqueueSandbox(ctx, waiting("w", "o", "", noon.Add(time.Hour)), store.Quota{Now: noon.Add(time.Minute)}); ok || err != nil {
		t.Fatal("there is a start left: ", ok, err)
	}
	if ok, err := st.EnqueueSandbox(ctx, waiting("w", "o", "", noon.Add(time.Hour)), store.Quota{Now: noon}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	claim := func(at time.Time) error {
		t.Helper()
		_, err := st.ClaimQueued(ctx, "w", "c", at, at.Add(time.Minute))
		must(t, err)
		return st.PlaceQueued(ctx, "c", ownedSandbox("w", "o"), store.Quota{Now: at})
	}
	wantLimit(t, claim(noon.Add(time.Second)), store.LimitStartsMinute)
	must(t, st.RequeueSandbox(ctx, "w", "c", nil, false))
	at := noon.Add(time.Minute)
	must(t, claim(at))
	wantLimit(t, startOne(t, st, "b", "o", at), store.LimitStartsMinute)
	must(t, st.RequeueSandbox(ctx, "w", "c", nil, true)) // it didn't start after all
	must(t, startOne(t, st, "b", "o", at))

	// Nobody waits for what never comes.
	set(store.OwnerChange{Limits: &store.OwnerLimits{MaxStarts: &proto.StartLimits{Minute: limit(0)}}})
	_, err := st.EnqueueSandbox(ctx, waiting("x", "o", "", noon), store.Quota{Now: noon})
	wantLimit(t, err, store.LimitStartsMinute)

	set(store.OwnerChange{Limits: &store.OwnerLimits{}, StartsBlocked: &proto.StartsBlocked{Code: "card_required", Message: "m"}})
	_, err = st.EnqueueSandbox(ctx, waiting("x", "o", "", noon), store.Quota{Now: noon})
	wantBlocked(t, err)
	wantBlocked(t, claim(at.Add(time.Hour)))
}

func wantBlocked(t *testing.T, err error) {
	t.Helper()
	var be *store.StartsBlockedError
	if !errors.As(err, &be) || be.Why.Code != "card_required" {
		t.Fatalf("not refused as blocked: %v", err)
	}
}

func testSnapshotsOfOwner(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	snap := func(id string) error {
		return st.CreateSnapshot(ctx, store.Snapshot{ID: id, OwnerID: "o", Name: id, NodeID: "n1", Runtime: "local", TemplateID: "t1", State: "creating"}, 1)
	}
	set := func(n int) {
		t.Helper()
		_, err := st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxSnapshots: limit(n)}})
		must(t, err)
	}
	must(t, snap("a"))
	if le := wantLimit(t, snap("b"), store.LimitSnapshots); le.Max != 1 || le.Used != 1 {
		t.Fatalf("the limit of the server: %+v", le)
	}
	set(2) // the owner's wins, both ways
	must(t, snap("b"))
	wantLimit(t, snap("c"), store.LimitSnapshots)
	set(-1)
	must(t, snap("c"))
	set(0)
	wantLimit(t, snap("d"), store.LimitSnapshots)
	if u, err := st.UseOfOwner(ctx, "o"); err != nil || u.Snapshots != 3 {
		t.Fatalf("%+v %v", u, err)
	}
}

func testRequests(t *testing.T, st store.Store) {
	defer st.Close()
	rs, ok := st.(store.ReplicaStore)
	if !ok {
		t.Skip("no replicas")
	}
	ctx, now := t.Context(), us(time.Now())
	for _, id := range []string{"r1", "r2"} {
		must(t, rs.RegisterReplica(ctx, store.Replica{ID: id, InternalAddr: "a", StartedAt: now, HeartbeatAt: now}, now.Add(-time.Hour)))
	}
	open := func(owner, replica string, n, most int, liveAfter time.Time, want bool) {
		t.Helper()
		if got, err := st.SetRequests(ctx, owner, replica, n, most, liveAfter); err != nil || got != want {
			t.Fatalf("%d requests of %s at %s: %v %v", n, owner, replica, got, err)
		}
	}
	old := now.Add(-time.Minute)
	open("o", "r1", 3, 4, old, true)
	open("o", "r2", 2, 4, old, false)
	open("o", "r2", 1, 4, old, true)
	open("o2", "r2", 4, 4, old, true)
	open("o", "r1", 4, 4, old, false)
	open("o", "r1", 2, -1, old, true) // fewer is always right
	open("o", "r2", 2, 4, old, true)
	open("o", "r1", 0, -1, old, true)
	open("o", "r2", 4, 4, old, true)
	// A replica that says nothing any more holds nothing.
	must(t, rs.HeartbeatReplica(ctx, "r1", now.Add(time.Minute)))
	open("o", "r1", 1, 4, old, false)
	open("o", "r1", 4, 4, now.Add(time.Second), true)
	must(t, rs.DeleteReplica(ctx, "r1"))
	open("o", "r2", 4, 4, old, true)
}

func testGuardDue(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs := ownersReady(t, st)
	due := func(want ...string) {
		t.Helper()
		l, err := st.ListGuardDue(ctx)
		must(t, err)
		got := map[string]bool{}
		for _, sb := range l {
			got[sb.ID] = true
		}
		if len(got) != len(want) {
			t.Fatalf("due: %v, want %v", got, want)
		}
		for _, id := range want {
			if !got[id] {
				t.Fatalf("due: %v, want %v", got, want)
			}
		}
	}
	set := func(b proto.StartsBlocked) proto.NodeGuard {
		t.Helper()
		o, err := st.SetOwner(ctx, "o", store.OwnerChange{StartsBlocked: &b})
		must(t, err)
		return store.GuardOf(&o, store.Sandbox{})
	}
	must(t, qs.CreateSandboxesWithQuota(ctx, []store.Sandbox{ownedSandbox("a", "o"), ownedSandbox("b", "o")}, store.Quota{}))
	must(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("c", "o2"), store.Quota{}))
	due()
	why := proto.StartsBlocked{Code: "card_required", Message: "Add a card.", URL: "https://example.com/x"}
	blocked := set(why)
	due("a", "b")
	o, err := st.GetOwner(ctx, "o")
	must(t, err)
	if o.StartsBlocked == nil || *o.StartsBlocked != why || blocked.NoStart == nil || *blocked.NoStart != why {
		t.Fatalf("%+v", o.StartsBlocked)
	}
	wantBlocked(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("d", "o"), store.Quota{}))
	must(t, st.MarkGuarded(ctx, "a", "n1", blocked))
	wantConflict(t, st.MarkGuarded(ctx, "b", "n2", blocked))
	wantConflict(t, st.MarkGuarded(ctx, "b", "n1", proto.NodeGuard{}))
	wantNotFound(t, st.MarkGuarded(ctx, "nobody", "n1", blocked))
	due("b")
	set(why) // no news
	due("b")
	// Another limit is none that a node has to know of.
	_, err = st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: limit(1)}})
	must(t, err)
	due("b")
	// A node that it moves to knows nothing.
	sb, err := st.GetSandbox(ctx, "a")
	must(t, err)
	must(t, st.UpdateSandbox(ctx, sb))
	due("b")
	sb.NodeID = "n2"
	must(t, st.UpdateSandbox(ctx, sb))
	due("a", "b")
	must(t, st.MarkGuarded(ctx, "a", "n2", blocked))
	must(t, st.MarkGuarded(ctx, "b", "n1", blocked))
	due()
	free := set(proto.StartsBlocked{})
	due("a", "b")
	if o, err = st.GetOwner(ctx, "o"); err != nil || o.StartsBlocked != nil {
		t.Fatalf("%+v %v", o.StartsBlocked, err)
	}
	wantConflict(t, st.MarkGuarded(ctx, "a", "n2", blocked)) // what an earlier look told
	must(t, st.MarkGuarded(ctx, "a", "n2", free))
	must(t, st.DeleteSandbox(ctx, "b"))
	due()
	// What an earlier look told may have got there after that: it is due again.
	wantConflict(t, st.MarkGuarded(ctx, "a", "n2", blocked))
	due("a")
	must(t, st.MarkGuarded(ctx, "a", "n2", free))
	due()
	wantConflict(t, st.MarkGuarded(ctx, "a", "n2", proto.NodeGuard{})) // nobody knows what it was told
	due("a")
	must(t, st.MarkGuarded(ctx, "a", "n2", free))
	if err := st.MarkGuarded(ctx, "b", "n1", free); err == nil {
		t.Fatal("one that is deleted was told")
	}
	due()

	// The time of one sandbox, for owners without limits too.
	must(t, st.ChangeSandbox(ctx, "c", store.SandboxChange{IdlePauseSec: limit(60)}))
	due("c")
	c, err := st.GetSandbox(ctx, "c")
	must(t, err)
	if c.IdlePauseSec != 60 {
		t.Fatalf("%+v", c)
	}
	old := store.GuardOf(nil, c)
	must(t, st.ChangeSandbox(ctx, "c", store.SandboxChange{IdlePauseSec: limit(-1)}))
	wantConflict(t, st.MarkGuarded(ctx, "c", "n1", old))
	c.IdlePauseSec = -1
	must(t, st.MarkGuarded(ctx, "c", "n1", store.GuardOf(nil, c)))
	due()

	// What holds from the start is due from the start.
	l := store.OwnerLimits{IdlePause: &proto.IdlePause{MinSec: 60, MaxSec: 1800}, MaxRun: &proto.MaxRun{StartSec: 7200, MostSec: 28800}, EgressRate: &proto.EgressRate{BytesPerSec: 6250000, BurstBytes: 512 << 20}}
	o, err = st.SetOwner(ctx, "o", store.OwnerChange{Limits: &l})
	must(t, err)
	if *o.Limits.IdlePause != *l.IdlePause || *o.Limits.MaxRun != *l.MaxRun || *o.Limits.EgressRate != *l.EgressRate {
		t.Fatalf("%+v", o.Limits)
	}
	due("a")
	must(t, st.MarkGuarded(ctx, "a", "n2", store.GuardOf(&o, store.Sandbox{})))
	must(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("e", "o"), store.Quota{}))
	due("e")
}

// testOwnerCPU: what one sandbox used too much of holds for the owner, whatever
// becomes of the sandbox.
func testOwnerCPU(t *testing.T, st store.Store) {
	ctx := t.Context()
	qs := ownersReady(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(h int) time.Time { return now.Add(time.Duration(h) * time.Hour) }
	is := func(what string, from, to int) {
		t.Helper()
		o, err := st.GetOwner(ctx, "o")
		must(t, err)
		l := (*proto.CPULimited)(nil)
		if o.CPU != nil {
			l = o.CPU.Limited
		}
		if to == 0 {
			if l != nil {
				t.Fatalf("%s: %+v", what, l)
			}
			return
		}
		if l == nil || !l.Since.Equal(at(from)) || !l.Until.Equal(at(to)) {
			t.Fatalf("%s: %+v, want %d to %d", what, l, from, to)
		}
		if o.CPULimited(at(to)) != nil || o.CPULimited(at(to).Add(-1)) == nil {
			t.Fatalf("%s: it doesn't end at its end", what)
		}
	}
	due := func() bool {
		t.Helper()
		l, err := st.ListGuardDue(ctx)
		must(t, err)
		for _, s := range l {
			o, err := st.GetOwner(ctx, s.OwnerID)
			must(t, err)
			must(t, st.MarkGuarded(ctx, s.ID, s.NodeID, store.GuardOf(&o, s)))
		}
		return len(l) > 0
	}
	set := func(l store.OwnerLimits) {
		t.Helper()
		_, err := st.SetOwner(ctx, "o", store.OwnerChange{Limits: &l})
		must(t, err)
	}
	must(t, st.LimitCPU(ctx, "nobody", at(0), at(24)))
	_, err := st.GetOwner(ctx, "nobody")
	wantNotFound(t, err)
	_, err = st.LiftCPU(ctx, "nobody", at(0))
	wantNotFound(t, err)

	must(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("a", "o"), store.Quota{}))
	must(t, st.LimitCPU(ctx, "o", at(0), at(24)))
	is("without the limit", 0, 0)
	shared := store.OwnerLimits{CPU: proto.CPUShared}
	set(shared)
	if !due() {
		t.Fatal("the node doesn't have to know")
	}
	must(t, st.LimitCPU(ctx, "o", at(0), at(24)))
	is("the first", 0, 24)
	if !due() {
		t.Fatal("the node doesn't hear of the limit")
	}
	must(t, st.LimitCPU(ctx, "o", at(0), at(24)))
	must(t, st.LimitCPU(ctx, "o", at(1), at(23)))
	is("nothing new", 0, 24)
	if due() {
		t.Fatal("the node is told what it knows")
	}
	must(t, st.LimitCPU(ctx, "o", at(5), at(29)))
	is("it goes on", 0, 29)
	must(t, st.DeleteSandbox(ctx, "a"))
	set(store.OwnerLimits{CPU: proto.CPUShared, MaxSandboxes: limit(3)})
	is("without the sandbox, with other limits", 0, 29)
	must(t, st.LimitCPU(ctx, "o", at(30), at(54)))
	is("another one", 30, 54)

	o, err := st.LiftCPU(ctx, "o", at(31))
	must(t, err)
	if o.CPU.Limited != nil || !o.CPU.Lifted.Equal(at(31)) {
		t.Fatalf("%+v", o.CPU)
	}
	is("lifted", 0, 0)
	must(t, st.LimitCPU(ctx, "o", at(30), at(54))) // late
	is("for what was before that", 0, 0)
	must(t, st.LimitCPU(ctx, "o", at(32), at(56)))
	is("after that", 32, 56)
	set(store.OwnerLimits{})
	is("not shared any more", 0, 0)
	if o, err = st.LiftCPU(ctx, "o", at(33)); err != nil || o.CPU != nil {
		t.Fatalf("%+v %v", o.CPU, err)
	}
	set(shared)
	is("shared again", 0, 0)
}

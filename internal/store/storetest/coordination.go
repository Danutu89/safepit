package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// RunCoordination executes the coordination conformance suite (replicas,
// leases, sandbox quota and rate-limit windows) against stores created by
// open. Every store.Store in this repo implements these optional interfaces
// (the memory store with single-process versions).
func RunCoordination(t *testing.T, open func(t *testing.T) store.Store) {
	t.Helper()
	t.Run("Replicas", func(t *testing.T) { testReplicas(t, open(t)) })
	t.Run("Leases", func(t *testing.T) { testLeases(t, open(t)) })
	t.Run("SandboxQuota", func(t *testing.T) { testSandboxQuota(t, open(t)) })
	t.Run("SandboxQuotaConcurrent", func(t *testing.T) { testSandboxQuotaConcurrent(t, open(t)) })
	t.Run("SandboxBatchQuota", func(t *testing.T) { testSandboxBatchQuota(t, open(t)) })
	t.Run("RateLimit", func(t *testing.T) { testRateLimit(t, open(t)) })
	t.Run("NodeRoutes", func(t *testing.T) { testNodeRoutes(t, open(t)) })
	t.Run("Settings", func(t *testing.T) { testSettings(t, open(t)) })
	t.Run("JoinTokens", func(t *testing.T) { testJoinTokens(t, open(t)) })
	t.Run("NodeTokenAdmin", func(t *testing.T) { testNodeTokenAdmin(t, open(t)) })
}

func testReplicas(t *testing.T, st store.Store) {
	defer st.Close()
	rs, ok := st.(store.ReplicaStore)
	if !ok {
		t.Fatalf("%T does not implement ReplicaStore", st)
	}
	ctx := context.Background()
	base := us(time.Now())
	staleBefore := base.Add(-10 * time.Second)
	r1 := store.Replica{ID: "rep-a", InternalAddr: "/tmp/a.sock", StartedAt: base, HeartbeatAt: base, Version: "1.2.3", Host: "h1", Instance: "gateway-1"}
	must(t, rs.RegisterReplica(ctx, r1, staleBefore))
	must(t, rs.RegisterReplica(ctx, store.Replica{ID: "rep-b", InternalAddr: "/tmp/b.sock", StartedAt: base, HeartbeatAt: base.Add(time.Second)}, staleBefore))

	list, err := rs.ListReplicas(ctx, base.Add(-10*time.Second))
	must(t, err)
	if len(list) != 2 || list[0].ID != "rep-a" || list[1].ID != "rep-b" || list[0].InternalAddr != "/tmp/a.sock" {
		t.Fatalf("replicas: %+v", list)
	}
	if a, b := list[0], list[1]; a.Version != "1.2.3" || a.Host != "h1" || a.Instance != "gateway-1" || b.Version != "" {
		t.Fatalf("what the replicas are: %+v", list)
	}
	if !list[0].StartedAt.Equal(base) || !list[0].HeartbeatAt.Equal(base) {
		t.Fatalf("replica times: %+v", list[0])
	}

	// Heartbeat moves the replica forward; a missing row is ErrNotFound.
	must(t, rs.HeartbeatReplica(ctx, "rep-a", base.Add(2*time.Second)))
	if err := rs.HeartbeatReplica(ctx, "missing", base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("heartbeat missing: %v", err)
	}
	list, _ = rs.ListReplicas(ctx, base.Add(time.Second))
	if len(list) != 2 || list[0].ID != "rep-a" || !list[0].HeartbeatAt.Equal(base.Add(2*time.Second)) {
		t.Fatalf("replicas after heartbeat: %+v", list)
	}

	// A draining replica stays in the list, also after its next heartbeats. One
	// that registers again says itself what it is.
	must(t, rs.DrainReplica(ctx, "rep-a"))
	must(t, rs.HeartbeatReplica(ctx, "rep-a", base.Add(3*time.Second)))
	if err := rs.DrainReplica(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("drain missing: %v", err)
	}
	list, _ = rs.ListReplicas(ctx, base.Add(time.Second))
	if len(list) != 2 || !list[0].Draining || list[1].Draining {
		t.Fatalf("replicas after a drain: %+v", list)
	}
	r1.Draining = true
	must(t, rs.RegisterReplica(ctx, r1, staleBefore))
	if list, _ = rs.ListReplicas(ctx, staleBefore); len(list) != 2 || !list[0].Draining {
		t.Fatalf("replicas after one that drains registered again: %+v", list)
	}
	r1.Draining = false
	must(t, rs.RegisterReplica(ctx, r1, staleBefore))
	if list, _ = rs.ListReplicas(ctx, staleBefore); len(list) != 2 || list[0].Draining {
		t.Fatalf("replicas after one that serves registered: %+v", list)
	}

	// A new registration prunes rows older than staleBefore.
	must(t, rs.RegisterReplica(ctx, store.Replica{ID: "rep-c", InternalAddr: "/tmp/c.sock", StartedAt: base.Add(30 * time.Second), HeartbeatAt: base.Add(30 * time.Second)}, base.Add(10*time.Second)))
	list, _ = rs.ListReplicas(ctx, base.Add(-time.Hour))
	if len(list) != 1 || list[0].ID != "rep-c" {
		t.Fatalf("replicas after prune: %+v", list)
	}

	must(t, rs.DeleteReplica(ctx, "rep-c"))
	if err := rs.HeartbeatReplica(ctx, "rep-c", base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted replica heartbeat: %v", err)
	}
	list, _ = rs.ListReplicas(ctx, base.Add(-time.Hour))
	if len(list) != 0 {
		t.Fatalf("replicas after delete: %+v", list)
	}
}

func testLeases(t *testing.T, st store.Store) {
	defer st.Close()
	ls, ok := st.(store.LeaseStore)
	if !ok {
		t.Fatalf("%T does not implement LeaseStore", st)
	}
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0).UTC()
	ttl := 15 * time.Second

	got, err := ls.AcquireLease(ctx, "reaper", "A", ttl, t0)
	must(t, err)
	if !got {
		t.Fatal("A should acquire a free lease")
	}
	got, err = ls.AcquireLease(ctx, "reaper", "B", ttl, t0.Add(time.Second))
	must(t, err)
	if got {
		t.Fatal("B acquired a held lease")
	}
	// The holder may acquire again (renewal through acquire).
	got, err = ls.AcquireLease(ctx, "reaper", "A", ttl, t0.Add(5*time.Second))
	must(t, err)
	if !got {
		t.Fatal("holder could not re-acquire")
	}
	got, err = ls.RenewLease(ctx, "reaper", "B", ttl, t0.Add(5*time.Second))
	must(t, err)
	if got {
		t.Fatal("B renewed a lease it does not hold")
	}
	got, err = ls.RenewLease(ctx, "reaper", "A", ttl, t0.Add(10*time.Second))
	must(t, err)
	if !got {
		t.Fatal("A could not renew held lease")
	}
	// Expired: renew fails, another holder can acquire.
	got, _ = ls.RenewLease(ctx, "reaper", "A", ttl, t0.Add(26*time.Second))
	if got {
		t.Fatal("renewed an expired lease")
	}
	got, err = ls.AcquireLease(ctx, "reaper", "B", ttl, t0.Add(26*time.Second))
	must(t, err)
	if !got {
		t.Fatal("B could not acquire an expired lease")
	}
	// Releasing by a non-holder is a no-op.
	must(t, ls.ReleaseLease(ctx, "reaper", "A"))
	got, _ = ls.AcquireLease(ctx, "reaper", "A", ttl, t0.Add(27*time.Second))
	if got {
		t.Fatal("A acquired after B took the lease")
	}
	must(t, ls.ReleaseLease(ctx, "reaper", "B"))
	got, err = ls.AcquireLease(ctx, "reaper", "A", ttl, t0.Add(27*time.Second))
	must(t, err)
	if !got {
		t.Fatal("A could not acquire a released lease")
	}
	// Different lease names are independent.
	got, err = ls.AcquireLease(ctx, "other", "B", ttl, t0)
	must(t, err)
	if !got {
		t.Fatal("independent lease not free")
	}
}

// Creates racing on the last free places (several replicas, one owner) must
// never exceed the quota nor fail for another reason.
func testSandboxQuotaConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	qs := st.(store.SandboxQuotaStore)
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k"}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready"}))
	const max, tries = 3, 16
	for round := range 5 {
		owner := fmt.Sprintf("racer%d", round)
		start := make(chan struct{})
		errs := make(chan error, tries)
		for i := range tries {
			go func() {
				<-start
				errs <- qs.CreateSandboxWithQuota(ctx, store.Sandbox{
					ID: fmt.Sprintf("%s-%d", owner, i), OwnerID: owner, TemplateID: "base", NodeID: "n1", Runtime: "local", State: "creating",
				}, store.Quota{Owner: max})
			}()
		}
		close(start)
		for range tries {
			if err := <-errs; err != nil && !errors.Is(err, store.ErrQuotaExceeded) {
				t.Errorf("create: %v", err)
			}
		}
		list, err := st.ListSandboxes(ctx, owner)
		must(t, err)
		if len(list) != max {
			t.Errorf("%s has %d sandboxes, want %d", owner, len(list), max)
		}
	}
}

func testSandboxQuota(t *testing.T, st store.Store) {
	defer st.Close()
	qs, ok := st.(store.SandboxQuotaStore)
	if !ok {
		t.Fatalf("%T does not implement SandboxQuotaStore", st)
	}
	ctx := context.Background()
	base := us(time.Now())
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k", CreatedAt: base}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready", CreatedAt: base}))

	mk := func(id, owner string) store.Sandbox {
		return store.Sandbox{ID: id, OwnerID: owner, TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running", CreatedAt: base}
	}
	must(t, qs.CreateSandboxWithQuota(ctx, mk("s1", "o1"), store.Quota{Owner: 2}))
	must(t, qs.CreateSandboxWithQuota(ctx, mk("s2", "o1"), store.Quota{Owner: 2}))
	err := qs.CreateSandboxWithQuota(ctx, mk("s3", "o1"), store.Quota{Owner: 2})
	if !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("over quota: %v", err)
	}
	var qe *store.QuotaError
	if !errors.As(err, &qe) || qe.Max != 2 {
		t.Fatalf("quota error type: %#v", err)
	}
	// Another owner has its own quota; max <= 0 is unlimited.
	must(t, qs.CreateSandboxWithQuota(ctx, mk("s4", "o2"), store.Quota{Owner: 2}))
	must(t, qs.CreateSandboxWithQuota(ctx, mk("s5", "o3"), store.Quota{Owner: 0}))
	must(t, qs.CreateSandboxWithQuota(ctx, mk("s6", "o3"), store.Quota{Owner: 0}))
	// Deleting a sandbox frees quota.
	must(t, st.DeleteSandbox(ctx, "s1"))
	must(t, qs.CreateSandboxWithQuota(ctx, mk("s3", "o1"), store.Quota{Owner: 2}))
	// So does losing one.
	must(t, qs.CreateSandboxWithQuota(ctx, mk("l1", "o4"), store.Quota{Owner: 1}))
	if ok, err := st.MarkSandboxLost(ctx, "l1", ""); err != nil || !ok {
		t.Fatalf("mark lost: %v %v", ok, err)
	}
	must(t, qs.CreateSandboxWithQuota(ctx, mk("l2", "o4"), store.Quota{Owner: 1}))
	must(t, st.DeleteSandbox(ctx, "l1"))
	must(t, st.DeleteSandbox(ctx, "l2"))
	// A key has a limit of its own, within the owner's: paused sandboxes count,
	// lost and deleted ones and those of other keys don't.
	keyed := func(id, key, state string) store.Sandbox {
		sb := mk(id, "o5")
		sb.APIKeyID, sb.State = key, state
		return sb
	}
	two := store.Quota{Owner: 4, Key: 2}
	must(t, qs.CreateSandboxWithQuota(ctx, keyed("k1", "a", "paused"), two))
	must(t, qs.CreateSandboxWithQuota(ctx, keyed("k2", "a", "running"), two))
	err = qs.CreateSandboxWithQuota(ctx, keyed("k3", "a", "running"), two)
	if !errors.As(err, &qe) || qe.Max != 2 || !qe.Key {
		t.Fatalf("over the key's quota: %#v", err)
	}
	must(t, qs.CreateSandboxWithQuota(ctx, keyed("k4", "b", "running"), two))
	must(t, st.DeleteSandbox(ctx, "k1"))
	must(t, qs.CreateSandboxWithQuota(ctx, keyed("k3", "a", "running"), two))
	if ok, err := st.MarkSandboxLost(ctx, "k3", ""); err != nil || !ok {
		t.Fatalf("mark lost: %v %v", ok, err)
	}
	must(t, qs.CreateSandboxWithQuota(ctx, keyed("k5", "a", "running"), two))
	must(t, qs.CreateSandboxWithQuota(ctx, keyed("k6", "", "running"), two))
	err = qs.CreateSandboxWithQuota(ctx, keyed("k7", "", "running"), two)
	if !errors.As(err, &qe) || qe.Max != 4 || qe.Key {
		t.Fatalf("over the owner's quota: %#v", err)
	}
	for _, id := range []string{"k2", "k3", "k4", "k5", "k6"} {
		must(t, st.DeleteSandbox(ctx, id))
	}
	// Duplicate ids are still ErrConflict.
	wantConflict(t, qs.CreateSandboxWithQuota(ctx, mk("s2", "o2"), store.Quota{Owner: 0}))
	list, err := st.ListSandboxes(ctx, "o1")
	must(t, err)
	if len(list) != 2 || !((list[0].ID == "s2" && list[1].ID == "s3") || (list[0].ID == "s3" && list[1].ID == "s2")) {
		t.Fatalf("o1 sandboxes: %+v", list)
	}
	all, _ := st.ListSandboxes(ctx, "")
	if len(all) != 5 {
		t.Fatalf("all sandboxes: %d", len(all))
	}
}

func testRateLimit(t *testing.T, st store.Store) {
	defer st.Close()
	rl, ok := st.(store.RateLimitStore)
	if !ok {
		t.Fatalf("%T does not implement RateLimitStore", st)
	}
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	for i := 0; i < 2; i++ {
		allowed, retry, err := rl.AllowRate(ctx, "key1", now, 1, 2)
		must(t, err)
		if !allowed || retry != 0 {
			t.Fatalf("call %d: allowed=%v retry=%d", i+1, allowed, retry)
		}
	}
	allowed, retry, err := rl.AllowRate(ctx, "key1", now, 1, 2)
	must(t, err)
	if allowed || retry != 1 {
		t.Fatalf("over limit: allowed=%v retry=%d", allowed, retry)
	}
	// Another key has its own window.
	allowed, _, err = rl.AllowRate(ctx, "key2", now, 1, 2)
	must(t, err)
	if !allowed {
		t.Fatal("other key refused")
	}
	// The next second is a fresh window.
	allowed, _, err = rl.AllowRate(ctx, "key1", now.Add(time.Second), 1, 2)
	must(t, err)
	if !allowed {
		t.Fatal("new window refused")
	}
	// Old windows are pruned and do not affect later requests.
	allowed, _, err = rl.AllowRate(ctx, "key1", now.Add(2*time.Minute), 1, 1)
	must(t, err)
	if !allowed {
		t.Fatal("request after prune refused")
	}
	// A longer window counts across seconds, survives pruning by other keys
	// and tells how long is left of it.
	base := time.Unix(1700000000-1700000000%300, 0)
	for i, want := range []bool{true, true, false} {
		allowed, retry, err = rl.AllowRate(ctx, "key3", base.Add(time.Duration(i)*100*time.Second), 300, 2)
		must(t, err)
		if allowed != want {
			t.Fatalf("5-minute window, call %d: allowed=%v", i+1, allowed)
		}
	}
	if retry != 100 {
		t.Fatalf("5-minute window: retry=%d, want 100", retry)
	}
	// To delete the old windows leaves the current one alone.
	must(t, rl.PruneRates(ctx, base.Add(299*time.Second), 300))
	if allowed, _, err = rl.AllowRate(ctx, "key3", base.Add(299*time.Second), 300, 2); err != nil || allowed {
		t.Fatalf("a full window after the old ones were deleted: allowed=%v, %v", allowed, err)
	}
	must(t, rl.PruneRates(ctx, base.Add(time.Hour), 300))
	if allowed, _, err = rl.AllowRate(ctx, "key3", base, 300, 1); err != nil || !allowed {
		t.Fatalf("the old window is still there: allowed=%v, %v", allowed, err)
	}
}

func testNodeRoutes(t *testing.T, st store.Store) {
	defer st.Close()
	rs, ok := st.(store.ReplicaStore)
	if !ok {
		t.Fatalf("%T does not implement ReplicaStore", st)
	}
	nrs, ok := st.(store.NodeRouteStore)
	if !ok {
		t.Fatalf("%T does not implement NodeRouteStore", st)
	}
	ctx := context.Background()
	now := us(time.Now())
	liveAfter, routeAfter := now.Add(-10*time.Second), now.Add(-10*time.Second)
	for _, id := range []string{"rep-a", "rep-b"} {
		must(t, rs.RegisterReplica(ctx, store.Replica{ID: id, InternalAddr: "/tmp/" + id + ".sock", StartedAt: now, HeartbeatAt: now}, now.Add(-time.Hour)))
	}
	must(t, nrs.ReplaceNodeRoutes(ctx, "rep-a", map[string]int{"node1": 4, "node2": 1}, now))
	must(t, nrs.ReplaceNodeRoutes(ctx, "rep-b", map[string]int{"node1": 2}, now.Add(time.Second)))

	got, err := nrs.ListNodeRoutes(ctx, "node1", "", liveAfter, routeAfter)
	must(t, err)
	if len(got) != 2 || got[0].ID != "rep-a" || got[1].ID != "rep-b" || got[1].InternalAddr != "/tmp/rep-b.sock" {
		t.Fatalf("routes node1: %+v", got)
	}
	// excludeReplicaID filters this replica out.
	got, err = nrs.ListNodeRoutes(ctx, "node1", "rep-a", liveAfter, routeAfter)
	must(t, err)
	if len(got) != 1 || got[0].ID != "rep-b" {
		t.Fatalf("routes excluding rep-a: %+v", got)
	}
	// Stale route rows and stale replicas are ignored.
	got, _ = nrs.ListNodeRoutes(ctx, "node1", "", now, now.Add(2*time.Second))
	if len(got) != 0 {
		t.Fatalf("stale routes returned: %+v", got)
	}
	// Replacing removes nodes no longer served by the replica.
	must(t, nrs.ReplaceNodeRoutes(ctx, "rep-a", map[string]int{"node2": 3}, now))
	got, _ = nrs.ListNodeRoutes(ctx, "node1", "", liveAfter, routeAfter)
	if len(got) != 1 || got[0].ID != "rep-b" {
		t.Fatalf("routes after replace: %+v", got)
	}
	got, _ = nrs.ListNodeRoutes(ctx, "node2", "", liveAfter, routeAfter)
	if len(got) != 1 || got[0].ID != "rep-a" {
		t.Fatalf("node2 routes: %+v", got)
	}
	// A replica whose tunnels are all in use comes after those that have one.
	must(t, nrs.ReplaceNodeRoutes(ctx, "rep-a", map[string]int{"node1": 0, "node2": 3}, now))
	got, _ = nrs.ListNodeRoutes(ctx, "node1", "", liveAfter, routeAfter)
	if len(got) != 2 || got[0].ID != "rep-b" || got[0].Busy || got[1].ID != "rep-a" || !got[1].Busy {
		t.Fatalf("routes with a busy one: %+v", got)
	}
	// One that drains comes last, whatever it has.
	must(t, rs.DrainReplica(ctx, "rep-b"))
	got, _ = nrs.ListNodeRoutes(ctx, "node1", "", liveAfter, routeAfter)
	if len(got) != 2 || got[0].ID != "rep-a" || got[0].Draining || got[1].ID != "rep-b" || !got[1].Draining || got[1].Busy {
		t.Fatalf("routes with a draining one: %+v", got)
	}
	must(t, nrs.DeleteNodeRoutes(ctx, "rep-a"))
	got, _ = nrs.ListNodeRoutes(ctx, "node2", "", liveAfter, routeAfter)
	if len(got) != 0 {
		t.Fatalf("routes after delete: %+v", got)
	}
}

func testSettings(t *testing.T, st store.Store) {
	defer st.Close()
	ss, ok := st.(store.SettingsStore)
	if !ok {
		t.Fatalf("%T does not implement SettingsStore", st)
	}
	ctx := context.Background()
	if _, err := ss.GetSetting(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing setting: %v", err)
	}
	won, err := ss.SetSettingIfAbsent(ctx, "join_token_enc", "enc-1")
	must(t, err)
	if !won {
		t.Fatal("first SetSettingIfAbsent did not insert")
	}
	won, err = ss.SetSettingIfAbsent(ctx, "join_token_enc", "enc-2")
	must(t, err)
	if won {
		t.Fatal("second SetSettingIfAbsent overwrote")
	}
	got, err := ss.GetSetting(ctx, "join_token_enc")
	must(t, err)
	if got != "enc-1" {
		t.Fatalf("setting = %q, want enc-1", got)
	}
	// SetSetting overwrites; SwapSetting only replaces the expected value.
	must(t, ss.SetSetting(ctx, "join_token_enc", "enc-3"))
	got, err = ss.GetSetting(ctx, "join_token_enc")
	must(t, err)
	if got != "enc-3" {
		t.Fatalf("setting after SetSetting = %q, want enc-3", got)
	}
	if ok, err := ss.SwapSetting(ctx, "join_token_enc", "enc-1", "enc-4"); err != nil || ok {
		t.Fatalf("swap with wrong old value: ok=%v err=%v", ok, err)
	}
	if ok, err := ss.SwapSetting(ctx, "join_token_enc", "enc-3", "enc-4"); err != nil || !ok {
		t.Fatalf("swap with right old value: ok=%v err=%v", ok, err)
	}
	got, _ = ss.GetSetting(ctx, "join_token_enc")
	if got != "enc-4" {
		t.Fatalf("setting after swap = %q, want enc-4", got)
	}
}

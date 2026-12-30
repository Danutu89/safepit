//go:build go1.25

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// clockReplica is a replica on st that runs on the clock of the bubble it is
// made in. Nothing dials it: it has no relay socket.
func clockReplica(t *testing.T, st store.Store, id string, mod func(*Config)) *testServer {
	return newTestServer(t, st, func(c *Config) {
		c.HA, c.ReplicaID, c.ClusterSecret = true, id, "cluster-secret-of-the-tests"
		if mod != nil {
			mod(c)
		}
	})
}

// after lets d pass and everything that was due in it finish.
func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// The lease decides which replica reaps. One that can't reach the store goes on
// for as long as its lease, and not longer: then another one has it.
func TestReaperLeaseWithoutTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newBadStore()
		st.breaks("AcquireLease", 1)
		s := clockReplica(t, st, "r1", nil)
		after(2 * leaseTickInterval)
		if s.IsLeader() {
			t.Fatal("a replica leads without a lease")
		}
		st.mend()
		after(2 * leaseTickInterval)
		if !s.IsLeader() {
			t.Fatal("nobody leads once the store is back")
		}

		st.breaks("RenewLease", 1)
		after(reaperLeaseTTL - 2*leaseTickInterval)
		if !s.IsLeader() || st.called("RenewLease") == 0 {
			t.Fatal("one failure of the store took the lease away")
		}
		st.breaks("AcquireLease", 1)
		after(4 * leaseTickInterval)
		if s.IsLeader() {
			t.Fatal("still leading after the lease expired")
		}
		if ok, err := st.Memory.AcquireLease(t.Context(), reaperLeaseName, "r2", reaperLeaseTTL, time.Now()); !ok || err != nil {
			t.Fatalf("another replica can't have the lease: %v %v", ok, err)
		}
	})
}

// A replica that finds its lease with another one stops at once.
func TestReaperLeaseTaken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newBadStore()
		s := clockReplica(t, st, "r1", nil)
		after(2 * leaseTickInterval)
		if !s.IsLeader() {
			t.Fatal("the only replica doesn't lead")
		}
		if err := st.Memory.ReleaseLease(t.Context(), reaperLeaseName, "r1"); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.Memory.AcquireLease(t.Context(), reaperLeaseName, "r2", reaperLeaseTTL, time.Now()); !ok || err != nil {
			t.Fatal(ok, err)
		}
		after(reaperLeaseRenew + 2*leaseTickInterval)
		if s.IsLeader() {
			t.Fatal("two replicas lead")
		}
		after(reaperLeaseTTL) // r2 is gone and renews nothing
		if !s.IsLeader() {
			t.Fatal("nobody leads after the other replica went away")
		}
	})
}

// Only the leader reaps, and another one goes on when it stops.
func TestOnlyTheLeaderReaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newBadStore()
		every := func(c *Config) { c.ReaperInterval = time.Second }
		if ok, err := st.AcquireLease(t.Context(), reaperLeaseName, "elsewhere", time.Hour, time.Now()); !ok || err != nil {
			t.Fatal(ok, err)
		}
		one := clockReplica(t, st, "r1", every)
		gone := time.Now().Add(-time.Minute)
		expired := func(id string) {
			t.Helper()
			if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "a", TemplateID: "base", State: "lost", ExpiresAt: &gone, UpdatedAt: gone}); err != nil {
				t.Fatal(err)
			}
		}
		left := func() int {
			t.Helper()
			l, err := st.Memory.ListSandboxes(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			return len(l)
		}
		expired("sb0")
		after(5 * time.Second)
		if n := left(); n != 1 {
			t.Fatal("a replica without the lease reaped")
		}
		if err := st.ReleaseLease(t.Context(), reaperLeaseName, "elsewhere"); err != nil {
			t.Fatal(err)
		}
		after(2 * leaseTickInterval)
		two := clockReplica(t, st, "r2", every)
		after(2 * time.Second)
		if !one.IsLeader() || two.IsLeader() {
			t.Fatalf("leading: %v and %v, want only the first", one.IsLeader(), two.IsLeader())
		}
		expired("sb1")
		after(3 * time.Second)
		if n := left(); n != 0 {
			t.Fatalf("%d expired sandboxes left by the leader", n)
		}
		one.Close()
		after(2 * leaseTickInterval)
		if !two.IsLeader() {
			t.Fatal("the lease of a replica that stopped wasn't let go")
		}
		expired("sb2")
		after(3 * time.Second)
		if n := left(); n != 0 {
			t.Fatalf("%d expired sandboxes left by the new leader", n)
		}
	})
}

// A replica whose row can't be written, or was cleared as too old, writes it
// again: without it the others don't find its tunnels.
func TestReplicaRowComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newBadStore()
		rows := func() int {
			t.Helper()
			l, err := st.Memory.ListReplicas(t.Context(), time.Now().Add(-replicaTTL))
			if err != nil {
				t.Fatal(err)
			}
			return len(l)
		}
		st.breaks("RegisterReplica", 1)
		s := clockReplica(t, st, "r1", nil)
		after(time.Second)
		if n := rows(); n != 0 {
			t.Fatalf("%d replicas on record", n)
		}
		st.mend()
		after(2 * replicaHeartbeatInterval)
		if n := rows(); n != 1 {
			t.Fatalf("%d replicas on record once the store is back", n)
		}

		// Another replica took it for a dead one.
		if err := st.Memory.DeleteReplica(context.Background(), "r1"); err != nil {
			t.Fatal(err)
		}
		after(2 * replicaHeartbeatInterval)
		if n := rows(); n != 1 {
			t.Fatalf("%d replicas on record after it was cleared", n)
		}

		// With a store that doesn't answer it gets old, and then new again.
		st.breaks("HeartbeatReplica", 1)
		after(replicaTTL + time.Second)
		if n := rows(); n != 0 {
			t.Fatal("a replica without heartbeats looks alive")
		}
		st.mend()
		after(2 * replicaHeartbeatInterval)
		if n := rows(); n != 1 {
			t.Fatal("the heartbeats didn't start again")
		}
		s.Close()
		if n := rows(); n != 0 {
			t.Fatal("a replica that stopped is still on record")
		}
	})
}

// A request that takes longer than its lock is still not done twice, also when
// one renewal of the lock is missed; its answer is kept for the ones after it.
func TestLongIdempotentCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newBadStore()
		s := newTestServer(t, st, nil)
		did := 0
		h := s.idempotent(func(w http.ResponseWriter, _ *http.Request) {
			did++
			time.Sleep(3 * callLock)
			writeJSON(w, http.StatusCreated, did)
		})
		ask := func() *httptest.ResponseRecorder {
			r := httptest.NewRequest("POST", "/v1/sandboxes", strings.NewReader("{}"))
			r.Header.Set(proto.HeaderIdempotencyKey, "k1")
			rec := httptest.NewRecorder()
			h(rec, r)
			return rec
		}
		st.on("RenewCall", func(n int) error {
			if n == 1 {
				return errChaos
			}
			return nil
		})
		first := make(chan *httptest.ResponseRecorder)
		go func() { first <- ask() }()
		for range 3 {
			after(callLock - time.Second)
			if rec := ask(); rec.Code != http.StatusConflict {
				t.Fatalf("while the first one runs: %d %s", rec.Code, rec.Body)
			}
		}
		if rec := <-first; rec.Code != http.StatusCreated {
			t.Fatalf("the first one: %d %s", rec.Code, rec.Body)
		}
		if rec := ask(); rec.Code != http.StatusCreated || rec.Header().Get(proto.HeaderReplayed) != "true" || did != 1 {
			t.Errorf("afterwards: %d %s, done %d times", rec.Code, rec.Body, did)
		}
	})
}

// A change of a policy waits for another one of the same sandbox, but not for
// ever: a replica that died with the lock mustn't hold its clients.
func TestEgressLockHeldElsewhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newBadStore()
		s := newTestServer(t, st, nil)
		hold := func(ttl time.Duration) {
			t.Helper()
			if ok, err := st.Memory.AcquireLease(t.Context(), "egress/sb1", "elsewhere", ttl, time.Now()); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		hold(time.Minute)
		_, err := s.lockEgress(t.Context(), "sb1")
		var ae *apiError
		if !errors.As(err, &ae) || ae.code != http.StatusServiceUnavailable || ae.retryAfter == 0 {
			t.Fatalf("a lock that is held: %v", err)
		}
		ctx, leave := context.WithTimeout(t.Context(), time.Second)
		defer leave()
		if _, err := s.lockEgress(ctx, "sb1"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a client that leaves: %v", err)
		}
		time.Sleep(time.Minute)
		hold(egressLockWait / 2)
		unlock, err := s.lockEgress(t.Context(), "sb1")
		if err != nil {
			t.Fatalf("a lock that runs out meanwhile: %v", err)
		}
		unlock()
		hold(time.Second) // it was let go
	})
}

//go:build go1.25

package gateway

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// All nodes together have a bound, which those that hang don't use up.
func TestReaperTotal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := newReaping(always)
		var now, most, done, stuck atomic.Int64
		list := make([]store.Sandbox, 50)
		began := time.Now()
		for node := range 4 {
			r.start(fmt.Sprint("stuck", node), func() {
				r.each(ctx, list, func(store.Sandbox) { stuck.Add(1); <-ctx.Done() })
			})
		}
		synctest.Wait()
		if n := stuck.Load(); n != reapTotal {
			t.Fatalf("%d at once, want %d", n, reapTotal)
		}
		for node := range 20 {
			r.start(fmt.Sprint("node", node), func() {
				r.each(ctx, list, func(store.Sandbox) {
					n := now.Add(1)
					defer now.Add(-1)
					for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
					}
					time.Sleep(100 * time.Millisecond)
					done.Add(1)
				})
			})
		}
		time.Sleep(reapSlow*4 + 10*time.Second)
		if done.Load() != 20*50 || most.Load() > reapTotal || stuck.Load() != 4*reapPerNode {
			t.Errorf("after %v: %d done, %d at once, %d stuck", time.Since(began), done.Load(), most.Load(), stuck.Load())
		}
		cancel()
		r.wg.Wait() // the rest of the lists is not begun
		if n := stuck.Load(); n != 4*reapPerNode {
			t.Errorf("%d were begun after the end", n-4*reapPerNode)
		}
		if len(r.places) != 0 || len(r.busy) != 0 {
			t.Errorf("left behind: %d places, %v", len(r.places), r.busy)
		}
	})
}

// slowDeletes takes its time to delete a record.
type slowDeletes struct{ *badStore }

func (s slowDeletes) EndSandbox(ctx context.Context, id string, end store.SandboxEnd, evs ...store.Event) error {
	time.Sleep(3 * time.Second)
	return s.badStore.EndSandbox(ctx, id, end, evs...)
}

// A replica that is no longer the one to reap begins nothing more, also in the
// middle of a round.
func TestReaperStopsWithItsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := slowDeletes{newBadStore()}
		s := clockReplica(t, st, "r1", func(c *Config) { c.ReaperInterval = time.Second })
		after(2 * leaseTickInterval)
		if !s.IsLeader() {
			t.Fatal("nobody leads")
		}
		gone := time.Now().Add(-time.Minute)
		for _, id := range numbered("sb", 100) {
			if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "a", NodeID: "n1", State: proto.StateLost, ExpiresAt: &gone, UpdatedAt: gone}); err != nil {
				t.Fatal(err)
			}
		}
		after(5 * time.Second)
		if err := st.ReleaseLease(t.Context(), reaperLeaseName, "r1"); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.AcquireLease(t.Context(), reaperLeaseName, "elsewhere", time.Hour, time.Now()); !ok || err != nil {
			t.Fatal(ok, err)
		}
		after(reaperLeaseRenew + 2*leaseTickInterval)
		if s.IsLeader() {
			t.Fatal("it still leads")
		}
		after(4 * time.Second) // what was begun ends
		n := s.left("sb")
		if n == 0 || n == 100 {
			t.Fatalf("%d left: the lease did not go in the middle", n)
		}
		after(time.Minute)
		if now := s.left("sb"); now != n {
			t.Errorf("%d more were deleted without the lease", n-now)
		}
	})
}

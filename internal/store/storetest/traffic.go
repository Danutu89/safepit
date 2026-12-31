package storetest

import (
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// testTraffic: the bucket of an owner is one for all who take from it.
func testTraffic(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	ts := st.(store.OwnerStore)
	r := proto.EgressRate{BytesPerSec: 1000, BurstBytes: 5000}
	for id, l := range map[string]store.OwnerLimits{"a": {OwnNodesRate: &r}, "b": {EgressRate: &r}} {
		_, err := ts.SetOwner(ctx, id, store.OwnerChange{Limits: &l})
		must(t, err)
	}
	ids := []string{"a", "b", "nobody"}
	for i := range 600 { // more than one query
		ids = append(ids, fmt.Sprint("o", i))
	}
	rates, err := ts.TrafficRates(ctx, ids)
	must(t, err)
	if !maps.Equal(rates, map[string]proto.EgressRate{"a": r}) {
		t.Fatalf("%v", rates)
	}

	start := time.Now().UTC().Truncate(time.Second)
	take := func(owner string, n int64, r proto.EgressRate, after time.Duration, want int64) {
		t.Helper()
		if left, err := ts.TakeTraffic(ctx, owner, n, r, start.Add(after)); err != nil || left != want {
			t.Fatalf("%d are left, %v, want %d", left, err, want)
		}
	}
	take("a", 1000, r, 0, 4000)
	take("a", 6000, r, 0, -2000) // whoever took them waits
	take("a", 0, r, time.Second, -1000)
	take("a", 0, r, 500*time.Millisecond, -1000) // a clock that is behind
	take("a", 0, r, time.Second, -1000)          // and the same second twice
	take("a", 500, r, 3*time.Second, 500)
	take("b", 1000, r, 0, 4000) // a bucket of its own
	take("a", -200, r, 3*time.Second, 700)
	take("a", -100_000, r, 3*time.Second, 5000)
	take("a", 0, r, time.Hour, 5000)
	take("a", 0, proto.EgressRate{BytesPerSec: 1, BurstBytes: 100}, time.Hour, 100)
	take("a", 0, r, time.Hour+time.Second, 1100)

	// Many at once: nothing is lost and nothing counts twice.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if _, err := ts.TakeTraffic(ctx, "c", 7, r, start); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	take("c", 0, r, 0, 5000-8*10*7)
}

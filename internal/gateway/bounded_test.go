package gateway

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// A bucket that refilled is the same as no bucket: it must not stay in memory
// for every key ever seen. One that still limits its key must stay.
func TestRateLimiterForgetsRefilledBuckets(t *testing.T) {
	l := newRateLimiter(0.01, 2) // 200 s to refill
	now := time.Now()
	for i := range 1000 {
		l.allow(fmt.Sprintf("old-%d", i), now)
	}
	now = now.Add(150 * time.Second)
	for range 2 {
		if ok, _ := l.allow("busy", now); !ok {
			t.Fatal("the burst was refused")
		}
	}
	now = now.Add(60 * time.Second)
	l.allow("other", now)
	if n := len(l.buckets); n != 2 {
		t.Errorf("%d buckets kept, want 2 (busy and other)", n)
	}
	if ok, retry := l.allow("busy", now); ok || retry < 1 {
		t.Errorf("a spent key was allowed after a cleanup (ok=%v, retry=%d)", ok, retry)
	}
}

// The per-owner lock goes away with its last user, and only then.
func TestOwnerLocksAreReleased(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	inside := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("owner-%d", i%4)
			unlock := s.lockOwner(id)
			defer unlock()
			mu.Lock()
			inside[id]++
			n := inside[id]
			mu.Unlock()
			if n != 1 {
				t.Errorf("%d holders of the lock of %s at once", n, id)
			}
			runtime.Gosched()
			mu.Lock()
			inside[id]--
			mu.Unlock()
		}()
	}
	wg.Wait()
	if n := len(s.ownerLocks.locks); n != 0 {
		t.Errorf("%d owner locks kept with nobody using them", n)
	}
}

package gateway

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// FuzzRateLimit runs random requests of a few keys through both limiters. In
// any stretch of time a key gets at most its burst plus what refills (the
// shared one: two windows' worth more), what another key does never costs it a
// request, and the wait in Retry-After is enough when nobody else uses the key.
func FuzzRateLimit(f *testing.F) {
	f.Add(5.0, 20, []byte{0, 0, 0, 1, 0, 200, 1, 0})
	f.Add(0.1, 0, []byte{0, 0, 0, 0, 0, 255, 0, 250, 0, 250})
	f.Add(0.3, 2, []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 130, 0, 131})
	f.Add(2.5, 0, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 3, 2, 40})
	f.Add(1000.0, 1, []byte{0, 0, 0, 1, 0, 2, 0, 3})
	f.Fuzz(func(t *testing.T, rate float64, burst int, ops []byte) {
		if !(rate >= 1e-3 && rate <= 1e6) || burst < 0 || burst > 1e6 || len(ops) > 400 {
			return
		}
		l := newRateLimiter(rate, burst)
		window, limit := l.window()
		if window < 1 || limit < 1 || float64(limit) > math.Max(l.burst, rate*float64(window)) {
			t.Fatalf("rate %v burst %d: %d requests in %d s", rate, burst, limit, window)
		}
		ctx := context.Background()
		shared := store.NewMemory()
		type taken struct{ local, shared []time.Time }
		keys := map[string]*taken{}
		alone := map[string]*rateLimiter{}
		now := time.Unix(1700000000, 0)
		for i := 0; i+1 < len(ops); i += 2 {
			key := string('a' + rune(ops[i]%3))
			// From 0 to about 7 hours, most of them short.
			now = now.Add(time.Duration(math.Pow(float64(ops[i+1]), 5) * float64(25*time.Nanosecond)))
			if keys[key] == nil {
				keys[key] = &taken{}
				alone[key] = newRateLimiter(rate, burst)
			}
			k := keys[key]

			ok, retry := l.allow(key, now)
			if same, _ := alone[key].allow(key, now); same != ok {
				t.Fatalf("rate %v burst %d: key %s allowed = %v among others, %v alone", rate, burst, key, ok, same)
			}
			if ok {
				k.local = append(k.local, now)
			} else {
				if retry < 1 {
					t.Fatalf("Retry-After %d", retry)
				}
				b := *l.buckets[key]
				later := &rateLimiter{rate: l.rate, burst: l.burst, buckets: map[string]*tokenBucket{key: &b}, swept: now}
				// The millisecond is for the rounding of the division.
				if ok, again := later.allow(key, now.Add(time.Duration(retry)*time.Second+time.Millisecond)); !ok {
					t.Fatalf("rate %v burst %d: refused after waiting the %d s of Retry-After, now %d s more", rate, burst, retry, again)
				}
			}

			ok, retry, err := shared.AllowRate(ctx, key, now, window, limit)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				k.shared = append(k.shared, now)
			} else if left := window - now.Unix()%window; int64(retry) != left {
				t.Fatalf("shared Retry-After %d, the window ends in %d s", retry, left)
			}
		}
		for key, k := range keys {
			for i := range k.local {
				got, span := float64(len(k.local)-i), k.local[len(k.local)-1].Sub(k.local[i]).Seconds()
				if got > l.burst+rate*span+1e-6*(1+rate*span) {
					t.Fatalf("rate %v burst %d: key %s got %v requests in %v s", rate, burst, key, got, span)
				}
			}
			for i := range k.shared {
				got, span := float64(len(k.shared)-i), k.shared[len(k.shared)-1].Sub(k.shared[i]).Seconds()
				if got > rate*span+2*float64(limit) {
					t.Fatalf("shared, rate %v burst %d: key %s got %v requests in %v s", rate, burst, key, got, span)
				}
			}
		}
	})
}

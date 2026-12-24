package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// The shared limiter of HA replicas keeps the configured sustained rate, also
// with a burst above it or a rate below one request per second.
func TestSharedRateLimitKeepsSustainedRate(t *testing.T) {
	for _, tc := range []struct {
		rate  float64
		burst int
	}{{5, 20}, {0.5, 0}, {5, 0}, {2.5, 0}, {0.01, 1}} {
		s := newTestServer(t, store.NewMemory(), func(c *Config) { c.HA = true; c.RateLimit = tc.rate; c.RateBurst = tc.burst })
		const seconds, perSecond = 600, 10
		start := time.Unix(1700000000, 0)
		allowed := 0
		for i := range seconds * perSecond {
			ok, retry, err := s.rateStore.AllowRate(context.Background(), "k", start.Add(time.Duration(i)*time.Second/perSecond), s.rateWindow, s.rateLimit)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				allowed++
			} else if retry < 1 {
				t.Fatalf("rate %v: Retry-After %d", tc.rate, retry)
			}
		}
		// A run can touch one window more than it covers.
		want := tc.rate * seconds
		if got := float64(allowed); got > want+2*float64(s.rateLimit) || got < want*0.75-float64(s.rateLimit) {
			t.Errorf("rate %v burst %d: %d requests allowed in %d s, want about %.0f", tc.rate, tc.burst, allowed, seconds, want)
		}
	}
}

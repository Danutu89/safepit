package gateway

import (
	"context"
	"path/filepath"
	"strings"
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

// A replica deletes the windows that are over by itself.
func TestReplicaPrunesTheRateLimit(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	long := time.Now().Add(-time.Hour)
	if ok, _, err := st.AllowRate(t.Context(), "k", long, 1, 1); err != nil || !ok {
		t.Fatal(ok, err)
	}
	newTestServer(t, st, func(c *Config) { c.HA, c.RateLimit, c.ClusterSecret = true, 5, strings.Repeat("s", 40) })
	eventually(t, "the window of an hour ago is deleted", func() bool {
		ok, _, err := st.AllowRate(t.Context(), "k", long, 1, 1)
		return err == nil && ok
	})
}

package gateway

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// Code that builds a gateway gets the same check as `sp server`: New refuses
// a rate limit that cannot work, also with HA, and starts nothing.
func TestNewRefusesUnusableRateLimit(t *testing.T) {
	for _, tc := range []struct {
		rate  float64
		burst int
		want  string
	}{
		{math.NaN(), 0, "--rate-limit NaN"},
		{math.Inf(1), 0, "--rate-limit +Inf"},
		{math.Inf(-1), 0, "--rate-limit -Inf"},
		{-1, 0, "--rate-limit -1"},
		{-1e-9, 0, "--rate-limit -1e-09"},
		{math.SmallestNonzeroFloat64, 0, "--rate-limit 5e-324"},
		{math.Nextafter(minRateLimit, 0), 0, "--rate-limit 0.00099"},
		{math.Nextafter(maxRateLimit, math.Inf(1)), 0, "--rate-limit 1.0000000000000001e+06"},
		{math.MaxFloat64, 0, "--rate-limit 1.79"},
		{math.NaN(), 5, "--rate-limit NaN"},
		{5, -1, "--rate-burst -1"},
		{5, math.MinInt, "--rate-burst -9223372036854775808"},
		{0, -1, "--rate-burst -1"},
		{5, maxRateBurst + 1, "--rate-burst 1000001"},
		{0, 1, "--rate-burst 1 has no effect without --rate-limit"},
		{0.001, 87, "--rate-burst 87"}, // 87000 s, a day has 86400
	} {
		for _, ha := range []bool{false, true} {
			s, err := New(Config{Store: store.NewMemory(), ReaperInterval: -1, HA: ha, RateLimit: tc.rate, RateBurst: tc.burst})
			if err == nil {
				s.Close()
				t.Errorf("rate %v burst %d ha %v: accepted", tc.rate, tc.burst, ha)
				continue
			}
			if s != nil {
				t.Errorf("rate %v burst %d ha %v: a gateway next to the error", tc.rate, tc.burst, ha)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("rate %v burst %d ha %v: %q does not say %q", tc.rate, tc.burst, ha, err, tc.want)
			}
		}
	}
}

// What New accepts limits, on both limiters, with a window and a refill time
// of at most a day. 0 is still no limit.
func TestNewAcceptsUsableRateLimit(t *testing.T) {
	for _, tc := range []struct {
		rate   float64
		burst  int
		window int64
		limit  int
	}{
		{0, 0, 0, 0},
		{math.Copysign(0, -1), 0, 0, 0},
		{0.5, 0, 2, 1},
		{0.5, 3, 6, 3},
		{1, 0, 1, 1},
		{2.5, 0, 2, 5},
		{10, 100, 10, 100},
		{minRateLimit, 0, 1000, 1},
		{0.001, 86, 86000, 86},
		{maxRateLimit, 0, 1, 1e6},
		{maxRateLimit, maxRateBurst, 1, 1e6},
		{12, maxRateBurst, 83334, 1000008},
	} {
		s := newTestServer(t, store.NewMemory(), func(c *Config) { c.HA = true; c.RateLimit = tc.rate; c.RateBurst = tc.burst })
		if s.rateWindow != tc.window || s.rateLimit != tc.limit {
			t.Errorf("rate %v burst %d: %d requests in %d s, want %d in %d", tc.rate, tc.burst, s.rateLimit, s.rateWindow, tc.limit, tc.window)
		}
		if limited := s.limiter != nil; limited != (tc.rate != 0) {
			t.Errorf("rate %v burst %d: limited = %v", tc.rate, tc.burst, limited)
		}
		if s.limiter == nil {
			continue
		}
		now := time.Unix(1700000000, 0)
		for range int(s.limiter.burst) {
			if ok, _ := s.limiter.allow("k", now); !ok {
				t.Fatalf("rate %v burst %d: refused inside the burst", tc.rate, tc.burst)
			}
		}
		if ok, retry := s.limiter.allow("k", now); ok || retry < 1 || retry > 86400 {
			t.Errorf("rate %v burst %d: after the burst allowed = %v, Retry-After %d", tc.rate, tc.burst, ok, retry)
		}
	}
}

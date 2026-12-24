package gateway

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// The rate limits that work. Within them a window, a refill and a Retry-After
// are at least a second and at most a day, and a window lets at most
// maxRateBurst+maxRateLimit requests through.
const (
	minRateLimit  = 0.001
	maxRateLimit  = 1_000_000
	maxRateBurst  = 1_000_000
	maxRateRefill = 24 * time.Hour
)

// CheckRateLimit tells whether rate and burst (Config.RateLimit and RateBurst)
// make a limit that works, or no limit at all when both are 0. Anything else
// is an error that names the `sp server` flag: a limit that silently does
// nothing is worse than none. New calls it; call it before to refuse a
// configuration before opening anything.
func CheckRateLimit(rate float64, burst int) error {
	// Written so that NaN, which compares false with everything, is refused.
	if rate != 0 && !(rate >= minRateLimit && rate <= maxRateLimit) {
		return fmt.Errorf("--rate-limit %v: must be 0 (no limit) or from %v to %d requests per second", rate, minRateLimit, maxRateLimit)
	}
	if burst < 0 || burst > maxRateBurst {
		return fmt.Errorf("--rate-burst %d: must be 0 (the rate limit, rounded up) or from 1 to %d", burst, maxRateBurst)
	}
	if rate == 0 {
		if burst != 0 {
			return fmt.Errorf("--rate-burst %d has no effect without --rate-limit: set --rate-limit too, or leave --rate-burst out", burst)
		}
		return nil
	}
	if float64(burst)/rate > maxRateRefill.Seconds() {
		return fmt.Errorf("--rate-burst %d takes more than %.0f hours to refill at --rate-limit %v: lower the burst or raise the limit", burst, maxRateRefill.Hours(), rate)
	}
	return nil
}

// rateLimiter is a per-API-key token bucket, in-memory per gateway process.
type rateLimiter struct {
	mu      sync.Mutex
	rate    float64 // tokens per second
	burst   float64
	buckets map[string]*tokenBucket
	swept   time.Time // last time the refilled buckets were dropped
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// newRateLimiter needs a rate above 0, and both values as CheckRateLimit wants
// them.
func newRateLimiter(rate float64, burst int) *rateLimiter {
	b := float64(burst)
	if b < 1 {
		b = math.Max(1, math.Ceil(rate))
	}
	return &rateLimiter{rate: rate, burst: b, buckets: map[string]*tokenBucket{}}
}

// window returns the fixed window (in seconds) and the requests allowed in it
// that stand for this bucket in the shared store: long enough for a full burst
// to refill, so the sustained rate stays at most rate.
func (l *rateLimiter) window() (sec int64, limit int) {
	w := math.Ceil(l.burst / l.rate)
	return int64(w), int(math.Max(l.burst, math.Floor(l.rate*w)))
}

// allow consumes one token for key. When refused it also returns the
// Retry-After value in whole seconds.
func (l *rateLimiter) allow(key string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b := l.buckets[key]
	if b == nil {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	secs := int(math.Ceil((1 - b.tokens) / l.rate))
	if secs < 1 {
		secs = 1
	}
	return false, secs
}

// sweep drops the buckets that are full again: a new one starts full, so their
// keys lose nothing. It runs at most once per refill time (and per minute).
func (l *rateLimiter) sweep(now time.Time) {
	if now.Sub(l.swept) < max(time.Minute, time.Duration(l.burst/l.rate*float64(time.Second))) {
		return
	}
	l.swept = now
	for key, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, key)
		}
	}
}

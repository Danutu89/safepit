package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// A lifetime is never shown as over, or as negative, while it lasts.
func FuzzHumanTimes(f *testing.F) {
	for _, d := range []int64{0, 1, -1, int64(time.Minute), int64(time.Hour) - 1, int64(24 * time.Hour), math.MaxInt64, math.MaxInt64 - 1, math.MinInt64} {
		f.Add(d)
	}
	f.Fuzz(func(t *testing.T, n int64) {
		d := time.Duration(n)
		if s := humanDuration(d); strings.Contains(s, "-") {
			t.Fatalf("humanDuration(%d) = %q", n, s)
		}
		s := humanUntil(d)
		if d <= 0 {
			if s != "expired" {
				t.Fatalf("humanUntil(%d) = %q", n, s)
			}
			return
		}
		num, ok := strings.CutPrefix(s, "in ")
		if !ok {
			t.Fatalf("humanUntil(%d) = %q", n, s)
		}
		unit := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}[num[len(num)-1]]
		var count int64
		if err := json.Unmarshal([]byte(num[:len(num)-1]), &count); err != nil || unit == 0 || count < 1 {
			t.Fatalf("humanUntil(%d) = %q", n, s)
		}
		// Rounded up: count-1 units are less than d, count units are not.
		if below := time.Duration(count-1) * unit; below >= d || d-below > unit {
			t.Fatalf("humanUntil(%d) = %q", n, s)
		}
	})
}

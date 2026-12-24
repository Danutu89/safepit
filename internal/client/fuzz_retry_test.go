package client

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func FuzzParseRetryAfter(f *testing.F) {
	for _, s := range []string{"3", "-1", "+5", "007", "10000000000", "99999999999999999999999", "1.5", "1e3", "0x10", "nan", "inf", "1_0",
		"Wed, 21 Dec 2026 12:00:05 GMT", "Sat, 01 Jan 0001 00:00:00 GMT", "Fri, 31 Dec 9999 23:59:59 GMT"} {
		f.Add(s)
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, v string) {
		d, ok := parseRetryAfter(v, now)
		if d < 0 || !ok && d != 0 {
			t.Fatalf("parseRetryAfter(%q) = %v, %v", v, d, ok)
		}
		// Digits are a number of seconds however many they are: reading them as
		// "no header" would retry at once.
		digits := strings.TrimSpace(v)
		if digits != "" && strings.Trim(digits, "0123456789") == "" {
			want := time.Duration(math.MaxInt32) * time.Second
			if n, err := strconv.ParseInt(digits, 10, 32); err == nil {
				want = time.Duration(n) * time.Second
			}
			if !ok || d != want {
				t.Fatalf("parseRetryAfter(%q) = %v, %v; want %v", v, d, ok, want)
			}
		}
	})
}

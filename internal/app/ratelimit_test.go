package app

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A rate limit that cannot work stops the start, with an error that names the
// flag: the operator would believe there is a limit when there is none. It
// happens before anything is made in the data dir.
func TestStartRefusesUnusableRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rate  float64
		burst int
		want  string
	}{
		{"NaN", math.NaN(), 0, "--rate-limit NaN"},
		{"+Inf", math.Inf(1), 0, "--rate-limit +Inf"},
		{"-Inf", math.Inf(-1), 0, "--rate-limit -Inf"},
		{"negative", -1, 0, "--rate-limit -1"},
		{"too small", 1e-300, 0, "--rate-limit 1e-300"},
		{"too large", 1e300, 0, "--rate-limit 1e+300"},
		{"negative burst", 5, -1, "--rate-burst -1"},
		{"burst without a limit", 0, 20, "--rate-burst 20"},
	} {
		for _, ha := range []bool{false, true} {
			name := tc.name
			if ha {
				name += " ha"
			}
			t.Run(name, func(t *testing.T) {
				dir, err := os.MkdirTemp("/tmp", "sp") // short: with HA it holds a socket
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.RemoveAll(dir) })
				a, err := Start(t.Context(), Config{Role: "gateway", DataDir: dir, Store: "sqlite", HA: ha, RateLimit: tc.rate, RateBurst: tc.burst})
				if err == nil {
					a.Close()
					t.Fatal("started")
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%q does not say %q", err, tc.want)
				}
				if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
					t.Errorf("left in the data dir: %v", left)
				}
			})
		}
	}
}

func TestStartAcceptsUsableRateLimit(t *testing.T) {
	for _, tc := range []struct {
		rate  float64
		burst int
	}{{0, 0}, {0.5, 0}, {0.5, 3}, {10, 0}, {10, 100}} {
		a, err := Start(t.Context(), Config{Role: "gateway", Store: "memory", RateLimit: tc.rate, RateBurst: tc.burst})
		if err != nil {
			t.Errorf("rate %v burst %d: %v", tc.rate, tc.burst, err)
			continue
		}
		a.Close()
	}
}

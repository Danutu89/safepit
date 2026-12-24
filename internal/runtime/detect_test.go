package runtime

import (
	"strings"
	"testing"
)

// noIsolation makes sure neither Firecracker nor runsc can be found.
func noIsolation(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

func TestAutoNeverFallsBackToLocalOnLinux(t *testing.T) {
	noIsolation(t)
	for _, pref := range []string{"", "auto"} {
		rt, err := open(pref, t.TempDir(), Options{}, machine{goos: "linux", newFirecracker: NewFirecracker})
		if err == nil {
			rt.Close()
			t.Fatalf("open(%q) = %s runtime, want an error: untrusted code would run unisolated", pref, rt.Name())
		}
		for _, want := range []string{"firecracker", "gvisor", "--runtime=local"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("open(%q) error %q does not mention %q", pref, err, want)
			}
		}
	}
}

func TestLocalRuntimeStaysAvailable(t *testing.T) {
	noIsolation(t)
	for _, c := range []struct{ pref, goos string }{{"local", "linux"}, {"local", "darwin"}, {"auto", "darwin"}} {
		rt, err := open(c.pref, t.TempDir(), Options{}, machine{goos: c.goos, newFirecracker: NewFirecracker})
		if err != nil {
			t.Fatalf("open(%q) on %s: %v", c.pref, c.goos, err)
		}
		if rt.Name() != "local" {
			t.Errorf("open(%q) on %s = %s, want local", c.pref, c.goos, rt.Name())
		}
		rt.Close()
	}
}

package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTool puts a program called name in the PATH that does nothing.
func fakeTool(t *testing.T, name string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
}

// Without KVM a server has gVisor, whose directory only one node may have.
func TestAutoTakesGVisorWithoutKVM(t *testing.T) {
	fakeTool(t, "runsc")
	noKVM := func(string) (*Firecracker, error) { return nil, errors.New("no /dev/kvm") }
	data := t.TempDir()
	m := machine{goos: "linux", newFirecracker: noKVM}
	opts := Options{BootTimeout: 7 * time.Second}
	for _, pref := range []string{"auto", "gvisor"} {
		rt, err := open(pref, data, opts, m)
		if err != nil {
			t.Fatalf("%s: %v", pref, err)
		}
		g, ok := rt.(*GVisor)
		if !ok || g.BootTimeout != opts.BootTimeout || g.TemplatesDir != DefaultTemplatesDir(data) || !strings.HasPrefix(g.DataDir, data) {
			t.Errorf("%s: %+v", pref, rt)
		}
		if again, err := open(pref, data, opts, m); err == nil {
			again.Close()
			t.Errorf("%s: two nodes have the same directory", pref)
		}
		rt.Close()
	}
}

func TestOpenSaysWhatIsMissing(t *testing.T) {
	noIsolation(t)
	noKVM := func(string) (*Firecracker, error) { return nil, errors.New("no /dev/kvm") }
	for pref, want := range map[string]string{"firecracker": "/dev/kvm", "gvisor": "runsc", "docker": "unknown runtime"} {
		rt, err := open(pref, t.TempDir(), Options{}, machine{goos: "linux", newFirecracker: noKVM})
		if err == nil {
			rt.Close()
			t.Errorf("%s was opened", pref)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want %q in it", pref, err, want)
		}
	}
}

// NewFirecracker says why it can't be used, before anything is written.
func TestNewFirecrackerWithoutAProgram(t *testing.T) {
	noIsolation(t)
	dir := filepath.Join(t.TempDir(), "vms")
	if _, err := NewFirecracker(dir); err == nil {
		t.Error("a Firecracker without its program")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("its directory was made")
	}
}

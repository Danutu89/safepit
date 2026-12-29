//go:build linux

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Doctor runs next to a live server and on a stopped one: it must not take
// the lock of the data directory, nor clear what a node left in it, nor
// create a data directory that is not there.
func TestSelectRuntimeLeavesTheDataDirAlone(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "runsc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	missing := filepath.Join(t.TempDir(), "missing")
	if rep := Run(NewProbe(), Options{DataDir: missing, Runtime: "gvisor"}); checkByName(t, rep, "data-dir").Status != StatusFail {
		t.Errorf("missing data directory: %+v", rep.Checks)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("doctor created the data directory (stat: %v)", err)
	}

	data := t.TempDir()
	left := filepath.Join(data, "containers", "sb1", "overlay")
	for _, dir := range []string{left, filepath.Join(data, "templates", "base", "rootfs")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The lock of a running node.
	lock, err := os.OpenFile(filepath.Join(data, "containers", ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if rt := checkByName(t, Run(NewProbe(), Options{DataDir: data, Runtime: "gvisor"}), "runtime"); strings.Contains(rt.Detail, "another sp node") {
		t.Errorf("next to a running node: %+v", rt)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	Run(NewProbe(), Options{DataDir: data, Runtime: "gvisor"})
	if _, err := os.Stat(left); err != nil {
		t.Errorf("doctor removed a sandbox of the node: %v", err)
	}
}

// Without Firecracker auto is gVisor, if it is there.
func TestSelectRuntimeAutoIsGVisor(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "runsc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if rt, err := NewProbe().SelectRuntime("auto"); rt != "gvisor" || err != nil {
		t.Errorf("auto: %q, %v", rt, err)
	}
}

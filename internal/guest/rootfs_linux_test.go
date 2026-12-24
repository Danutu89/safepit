//go:build linux

package guest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestInitEnvCompletesKernelEnv(t *testing.T) {
	got := initEnv([]string{"HOME=/", "TERM=linux"})
	want := []string{"TERM=linux", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root"}
	if !slices.Equal(got, want) {
		t.Errorf("initEnv = %q, want %q", got, want)
	}
	own := []string{"PATH=/opt/bin", "HOME=/home/me"}
	if got := initEnv(own); !slices.Equal(got, own) {
		t.Errorf("initEnv changed an explicit environment: %q", got)
	}
}

func TestLinkDevFDs(t *testing.T) {
	dev := t.TempDir()
	for range 2 { // a second boot stage finds them in place
		if err := linkDevFDs(dev); err != nil {
			t.Fatal(err)
		}
	}
	if to, _ := os.Readlink(filepath.Join(dev, "fd")); to != "/proc/self/fd" {
		t.Errorf("fd -> %q", to)
	}
}

func TestDeviceSectors(t *testing.T) {
	sys := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sys, "254:1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sys, "254:1", "size"), []byte("8388608\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := deviceSectors(sys, unix.Mkdev(254, 1))
	if err != nil || n != 8388608 {
		t.Errorf("deviceSectors = %d, %v", n, err)
	}
}

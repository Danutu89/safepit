//go:build linux

package guest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// The kernel hears of a bigger disk a moment after it is one.
func TestAwaitSectors(t *testing.T) {
	sys := t.TempDir()
	size := filepath.Join(sys, "254:1", "size")
	write := func(n string) {
		t.Helper()
		if err := os.WriteFile(size+".new", []byte(n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(size+".new", size); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(size), 0o755); err != nil {
		t.Fatal(err)
	}
	write("2048")
	dev := unix.Mkdev(254, 1)
	got := make(chan uint64, 1)
	go func() {
		n, _ := awaitSectors(t.Context(), sys, dev, 4096)
		got <- n
	}()
	select {
	case n := <-got:
		t.Fatalf("did not wait: %d", n)
	case <-time.After(50 * time.Millisecond):
	}
	write("8192")
	if n := <-got; n != 8192 {
		t.Fatalf("got %d sectors", n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := awaitSectors(ctx, sys, dev, 1<<20); err == nil || !strings.Contains(err.Error(), "still has 4 MiB, not 512") {
		t.Fatalf("a disk that does not grow: %v", err)
	}
}

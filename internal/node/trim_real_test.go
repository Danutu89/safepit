//go:build linux

package node

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// TestRealFirecrackerIdleSandboxIsTrimmed: what was deleted in a sandbox is not
// in the snapshot of its hibernation, which nobody asked for. It needs what
// TestRealFirecrackerLifecycle of internal/runtime does.
func TestRealFirecrackerIdleSandboxIsTrimmed(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	if _, err := exec.LookPath("jailer"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs root and the jailer in PATH")
	}
	dir := shortTempDir(t)
	for _, name := range []string{"vmlinux", "templates"} {
		if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	n := firecrackerNode(t, dir, false)
	defer n.Close()
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb", MemoryMiB: 128}); err != nil {
		t.Fatal(err)
	}
	onHost := func(path string) int64 {
		t.Helper()
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil {
			t.Fatal(err)
		}
		return st.Blocks >> 11
	}
	disks, err := filepath.Glob(filepath.Join(dir, "vms", "*", "sb", "root", "rootfs.ext4"))
	if err != nil || len(disks) != 1 {
		t.Fatalf("disks %v %v", disks, err)
	}
	e, err := n.acquire(t.Context(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	guestSays(t, e, `echo kept > /root/note; dd if=/dev/urandom of=/root/large bs=1M count=40 2>/dev/null; sync; echo ok`, "ok\n")
	written := onHost(disks[0])
	guestSays(t, e, `rm /root/large; sync; echo ok`, "ok\n")
	start := time.Now()
	for n.reap(t.Context()); ; n.reap(t.Context()) {
		if s, err := n.Get("sb"); err == nil && s.State == proto.StateHibernated {
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("the sandbox was not hibernated")
		}
		time.Sleep(5 * time.Millisecond)
	}
	blob := filepath.Join(dir, "snapshots", hibernatePrefix("sb"), "rootfs")
	hibernated := onHost(blob)
	t.Logf("on the host: written %d MiB, hibernated %d MiB, after %s", written, hibernated, time.Since(start).Round(time.Millisecond))
	if hibernated > written-35 {
		t.Errorf("the hibernated disk has %d MiB of the %d MiB from before 40 were deleted", hibernated, written)
	}
	if e, err = n.acquire(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	guestSays(t, e, `cat /root/note; dmesg | grep -ciE 'ext4.*error|i/o error'`, "kept\n0\n")
}

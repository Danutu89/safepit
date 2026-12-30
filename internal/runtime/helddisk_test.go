package runtime

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f *Firecracker) mustHave(t *testing.T, path, prefix string) {
	t.Helper()
	if b, err := os.ReadFile(path); err != nil || !bytes.HasPrefix(b, []byte(prefix)) {
		t.Fatalf("%s: %.10q, %v; want %q", path, b, err, prefix)
	}
}

func TestSandboxBootsAgainOnItsHeldDisk(t *testing.T) {
	fc, ctl := newResizeVMs(t)
	if err := fc.Halt(t.Context(), "sb1"); err == nil {
		t.Fatal("a VM was ended whose disk nobody keeps")
	}
	fc.mustHave(t, fc.testDisk("sb1"), "ROOTFS-BASE")
	if _, err := fc.Reboot(t.Context(), Spec{ID: "sb1", DiskMiB: 2}); err == nil {
		t.Fatal("booted without a disk")
	}
	for range 2 {
		if err := fc.HoldDisk("sb1"); err != nil {
			t.Fatal(err)
		}
	}
	fh, err := os.OpenFile(fc.testDisk("sb1"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString("MY-FILES")
	fh.Close()
	if _, err := fc.Reboot(t.Context(), Spec{ID: "sb1", DiskMiB: 2}); err == nil {
		t.Fatal("two VMs on one disk")
	}
	if err := fc.Halt(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(fc.testDisk("sb1"))); !os.IsNotExist(err) {
		t.Fatalf("the directory of the VM is left: %v", err)
	}
	// The next process takes the disk for none of its leftovers.
	if names, _ := leftovers(fc.DataDir); len(names) != 0 {
		t.Fatalf("leftovers: %v", names)
	}
	ctl.takeCalls()
	ctl.refuse = func(p string) bool { return p == "/actions" }
	if _, err := fc.Reboot(t.Context(), Spec{ID: "sb1", DiskMiB: 2}); err == nil {
		t.Fatal("a VM that does not start looks like it does")
	}
	ctl.refuse = nil
	fc.mustHave(t, fc.heldDisk("sb1"), "MY-FILES")
	ctl.takeCalls()
	if _, err := fc.Reboot(t.Context(), Spec{ID: "sb1", Name: "sb1", VCPUs: 1, MemoryMiB: 256, DiskMiB: 3, Durable: true}); err != nil {
		t.Fatal(err)
	}
	fc.mustHave(t, fc.testDisk("sb1"), "MY-FILES")
	if got, _ := fc.DiskMiB("sb1"); got != 3 {
		t.Errorf("the disk has %d MiB", got)
	}
	durable := false
	for _, c := range ctl.takeCalls() {
		durable = durable || c.Path == "/drives/rootfs" && strings.Contains(c.Body, `"cache_type":"Writeback"`)
	}
	if !durable {
		t.Error("what the guest syncs does not reach the disk of the machine")
	}
	if err := fc.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if fc.HasDisk("sb1") {
		t.Error("the disk of a destroyed sandbox is kept")
	}
}

func TestDestroyWithoutAVMRemovesTheDisk(t *testing.T) {
	fc, _ := newResizeVMs(t)
	if err := fc.HoldDisk("sb1"); err != nil {
		t.Fatal(err)
	}
	if err := fc.Halt(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := fc.Destroy(t.Context(), "sb1"); err != nil || fc.HasDisk("sb1") {
		t.Fatalf("%v, kept: %v", err, fc.HasDisk("sb1"))
	}
}

func TestCloseAndSweepKeepOnlyTheDisksOfServices(t *testing.T) {
	fc, _ := newResizeVMs(t)
	if err := fc.HoldDisk("sb1"); err != nil {
		t.Fatal(err)
	}
	if err := fc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fc.SweepDisks(map[string]bool{"sb1": true}); err != nil || !fc.HasDisk("sb1") {
		t.Fatalf("%v, kept: %v", err, fc.HasDisk("sb1"))
	}
	if err := fc.SweepDisks(nil); err != nil || fc.HasDisk("sb1") {
		t.Fatalf("%v, kept: %v", err, fc.HasDisk("sb1"))
	}
}

// The VMM owns the directory of its files, and may put anything in the place of
// its disk.
func TestHoldDiskFollowsNoLink(t *testing.T) {
	fc, _ := newResizeVMs(t)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fc.testDisk("sb1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, fc.testDisk("sb1")); err != nil {
		t.Fatal(err)
	}
	if err := fc.HoldDisk("sb1"); err == nil || fc.HasDisk("sb1") {
		t.Fatalf("a link was taken for a disk: %v", err)
	}
}

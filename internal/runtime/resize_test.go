package runtime

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
)

// newResizeVMs is a runtime with fake VMMs and one sandbox, sb1, of 2 MiB.
func newResizeVMs(t *testing.T) (*Firecracker, *fakeVMMCtl) {
	t.Helper()
	base := shortTempDir(t, "spfc-")
	tmpl := filepath.Join(base, "templates", "base")
	if err := os.MkdirAll(tmpl, 0o755); err != nil {
		t.Fatal(err)
	}
	for p, s := range map[string]string{filepath.Join(base, "vmlinux"): "KERNEL", filepath.Join(tmpl, "rootfs.ext4"): "ROOTFS-BASE"} {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(base, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	g, err := guest.New(guest.Config{Root: root, StateDir: filepath.Join(base, "state")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	ctl := &fakeVMMCtl{guest: g.ControlHandler()}
	fc := &Firecracker{
		Binary: "/usr/bin/firecracker", KernelPath: filepath.Join(base, "vmlinux"), TemplatesDir: filepath.Join(base, "templates"),
		DataDir: filepath.Join(base, "vms"), CPUTemplate: "T2", FirecrackerVersion: "Firecracker v1.16.0", StartVMM: ctl.start,
	}
	t.Cleanup(func() { fc.Close() })
	if _, err := fc.Create(t.Context(), Spec{ID: "sb1", VCPUs: 1, MemoryMiB: 256, DiskMiB: 2}); err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	return fc, ctl
}

func (f *Firecracker) testDisk(id string) string { return filepath.Join(f.DataDir, id, "rootfs.ext4") }

func TestGrowDiskWhileItRuns(t *testing.T) {
	fc, ctl := newResizeVMs(t)
	if err := fc.GrowDisk(t.Context(), "sb1", 5); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, ctl.takeCalls(), []wantCall{{"PATCH", "/drives/rootfs", fcDriveUpdate{DriveID: "rootfs", PathOnHost: "rootfs.ext4"}}})
	if got, err := fc.DiskMiB("sb1"); err != nil || got != 5 {
		t.Fatalf("the disk has %d MiB, %v", got, err)
	}
	// It never cuts: that would destroy the filesystem.
	if err := fc.GrowDisk(t.Context(), "sb1", 3); err != nil {
		t.Fatal(err)
	}
	if got, _ := fc.DiskMiB("sb1"); got != 5 {
		t.Fatalf("the disk has %d MiB after a smaller size", got)
	}
	if b, _ := os.ReadFile(fc.testDisk("sb1")); !bytes.HasPrefix(b, []byte("ROOTFS-BASE")) {
		t.Fatal("the files are gone")
	}
	if err := fc.GrowDisk(t.Context(), "nobody", 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such sandbox: %v", err)
	}
	ctl.refuse = func(p string) bool { return p == "/drives/rootfs" }
	if err := fc.GrowDisk(t.Context(), "sb1", 6); err == nil {
		t.Fatal("what the VMM refuses looks like it worked")
	}
}

// The VMM owns the directory of its files: a link there must not have the node
// change another file.
func TestGrowDiskFollowsNoLink(t *testing.T) {
	fc, _ := newResizeVMs(t)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	disk := fc.testDisk("sb1")
	if err := os.Remove(disk); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, disk); err != nil {
		t.Fatal(err)
	}
	if err := fc.GrowDisk(t.Context(), "sb1", 5); err == nil {
		t.Fatal("a link was taken for a disk")
	}
	if _, err := fc.StartFrom(t.Context(), "sb1", Spec{ID: "sb1-b"}); err == nil {
		t.Fatal("a link was started from")
	}
	if st, err := os.Stat(victim); err != nil || st.Size() != 1 {
		t.Fatalf("the other file: %v, %v", st, err)
	}
}

func TestStartFromTheDiskOfAnother(t *testing.T) {
	fc, ctl := newResizeVMs(t)
	if err := os.WriteFile(fc.testDisk("sb1"), append([]byte("MY-FILES"), make([]byte, 2<<20-8)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fc.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := fc.StartFrom(t.Context(), "sb1", Spec{ID: "sb1-b", Name: "sb1", VCPUs: 2, MemoryMiB: 512, DiskMiB: 4}); err != nil {
		t.Fatal(err)
	}
	calls := ctl.takeCalls()
	if len(calls) == 0 || calls[0].Path != "/machine-config" {
		t.Fatalf("calls: %+v", calls)
	}
	assertJSON(t, calls[0].Body, mustJSON(t, fcMachineConfig{VCPUCount: 2, MemSizeMiB: 512, CPUTemplate: "T2"}))
	for id, want := range map[string]int{"sb1": 2, "sb1-b": 4} {
		b, err := os.ReadFile(fc.testDisk(id))
		if err != nil || !bytes.HasPrefix(b, []byte("MY-FILES")) || len(b) != want<<20 {
			t.Fatalf("%s: %d bytes, %.8q, %v", id, len(b), b, err)
		}
	}
	// One that fails leaves nothing behind but the old one.
	ctl.refuse = func(p string) bool { return p == "/actions" }
	if _, err := fc.StartFrom(t.Context(), "sb1", Spec{ID: "sb1-c"}); err == nil {
		t.Fatal("a VM that does not start looks like it does")
	}
	if _, err := os.Stat(filepath.Dir(fc.testDisk("sb1-c"))); !os.IsNotExist(err) {
		t.Fatalf("left on the disk: %v", err)
	}
	if _, err := os.Stat(fc.testDisk("sb1")); err != nil {
		t.Fatal(err)
	}
}

// ext4Image makes one of 64 MiB with a file of 8 MiB in it.
func ext4Image(t *testing.T) (path string, file []byte) {
	t.Helper()
	for _, bin := range []string{"mke2fs", "debugfs", "e2fsck", "resize2fs"} {
		if _, err := findTool(bin); err != nil {
			t.Skipf("needs e2fsprogs: %v", err)
		}
	}
	tree := t.TempDir()
	file = bytes.Repeat([]byte("0123456789abcdef"), 8<<20/16)
	if err := os.WriteFile(filepath.Join(tree, "f"), file, 0o644); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "disk.ext4")
	mke2fs, _ := findTool("mke2fs")
	if out, err := exec.Command(mke2fs, "-q", "-t", "ext4", "-d", tree, path, "64M").CombinedOutput(); err != nil {
		t.Fatalf("mke2fs: %v\n%s", err, out)
	}
	return path, file
}

func TestShrinkExt4(t *testing.T) {
	path, file := ext4Image(t)
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if err := shrinkExt4(t.Context(), fh, 32, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := fh.Stat(); st.Size() != 32<<20 {
		t.Fatalf("the image has %d bytes", st.Size())
	}
	fsck, _ := findTool("e2fsck")
	if out, err := exec.Command(fsck, "-f", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("the smaller filesystem has errors: %v\n%s", err, out)
	}
	debugfs, _ := findTool("debugfs")
	got := filepath.Join(t.TempDir(), "f")
	if out, err := exec.Command(debugfs, "-R", "dump /f "+got, path).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if b, err := os.ReadFile(got); err != nil || !bytes.Equal(b, file) {
		t.Fatalf("the file has %d bytes, %v", len(b), err)
	}

	// Less than the files take: refused, and nothing is cut.
	var se *ShrinkError
	if err := shrinkExt4(t.Context(), fh, 4, nil); !errors.As(err, &se) || !strings.Contains(se.Error(), "resize2fs") {
		t.Fatalf("a disk smaller than its files: %v", err)
	}
	if st, _ := fh.Stat(); st.Size() != 32<<20 {
		t.Fatalf("cut to %d bytes all the same", st.Size())
	}
}

func TestShrinkOfNoFilesystem(t *testing.T) {
	path, _ := ext4Image(t)
	if err := os.WriteFile(path, make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var se *ShrinkError
	if err := shrinkExt4(t.Context(), fh, 4, nil); !errors.As(err, &se) || !strings.Contains(se.Why, "e2fsck can't correct") {
		t.Fatalf("got %v", err)
	}
}

func TestShrinkWithoutTheTools(t *testing.T) {
	if _, err := findTool("safepit-no-such-tool"); err == nil || !strings.Contains(err.Error(), "can't be made smaller") {
		t.Fatalf("got %v", err)
	}
}

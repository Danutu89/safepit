//go:build linux

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// liveFirecracker is a node whose sandboxes may grow to 2 vCPUs and 1 GiB while
// they run, and whose template has a toolchain.img with the file "tool".
func liveFirecracker(t *testing.T, tool []byte) *Firecracker {
	t.Helper()
	f := realFirecracker(t, Options{LiveMaxVCPUs: 2, LiveMaxMemoryMiB: 1024})
	// The templates of the machine are not touched.
	files := t.TempDir()
	if err := os.WriteFile(filepath.Join(files, "tool"), tool, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(f.TemplatesDir, "base")
	f.TemplatesDir = filepath.Join(filepath.Dir(f.DataDir), "own-templates")
	dir := filepath.Join(f.TemplatesDir, "base")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	names, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range names {
		if e.Name() == toolchainFile {
			continue
		}
		if err := os.Symlink(filepath.Join(src, e.Name()), filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(dir, toolchainFile)
	if err := os.WriteFile(image, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, 64<<20); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-b", "4096", "-O", "^has_journal", "-d", files, image).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
	return f
}

// warmSize has a template snapshot made for the size of spec: that needs a sandbox
// of it while no other one is being made.
func warmSize(t *testing.T, f *Firecracker, spec Spec) {
	t.Helper()
	waitWarm(t, f)
	spec.ID = "size"
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	waitWarm(t, f)
}

// liveSize is what a guest and the cgroup of its VMM say of its size.
type liveSize struct{ cpus, memoryMiB, cpuMax, memoryMaxMiB int }

func sizeNow(t *testing.T, f *Firecracker, id string, c *guest.Client) (s liveSize) {
	t.Helper()
	out := strings.Fields(realShell(t, c, "nproc; awk '/^MemTotal/ {print int($2/1024)}' /proc/meminfo").Stdout)
	if len(out) != 2 {
		t.Fatalf("%s: %q", id, out)
	}
	_, cg := vmmProcess(t, f.vmName(id))
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", cg, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	num := func(v string) int {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return n
	}
	quota, period, _ := strings.Cut(read("cpu.max"), " ")
	return liveSize{num(out[0]), num(out[1]), num(quota) / num(period), num(read("memory.max")) >> 20}
}

// checkSize wants a guest of this size, held to it by its cgroup. The kernel of
// the guest keeps some of the memory for itself.
func checkSize(t *testing.T, f *Firecracker, id string, c *guest.Client, cpus, memMiB int) {
	t.Helper()
	got := sizeNow(t, f, id, c)
	t.Logf("%s: %+v", id, got)
	if got.cpus != cpus || got.cpuMax != cpus || got.memoryMiB > memMiB || got.memoryMiB < memMiB*3/4 || got.memoryMaxMiB != memMiB+128 {
		t.Fatalf("%s has %+v, want %d CPUs and %d MiB", id, got, cpus, memMiB)
	}
}

// TestRealFirecrackerLiveResize gives a VM more CPUs and memory while it runs and
// takes them back, and does it again to what was made of it: the programs of the
// guest go on.
func TestRealFirecrackerLiveResize(t *testing.T) {
	f := liveFirecracker(t, []byte("tool\n"))
	ctx := t.Context()
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "live", VCPUs: 1, MemoryMiB: 256, DiskMiB: 100}
	resize := func(id string, cpus, memMiB int) {
		t.Helper()
		step(t, "resize "+id, func() error {
			return errors.Join(f.ResizeMemory(ctx, id, memMiB), f.ResizeCPUs(ctx, id, cpus))
		})
	}
	// Uses more than the first memory, so that the new part is really there.
	const fill = "mkdir -p /mnt/m && mount -t tmpfs -o size=900m m /mnt/m && head -c 400000000 /dev/zero | tr '\\0' x > /mnt/m/f && wc -c < /mnt/m/f"
	const empty = "umount /mnt/m; echo 3 > /proc/sys/vm/drop_caches; echo ok"

	step(t, "create", func() error { _, err := f.Create(ctx, spec); return err })
	c := realFCGuest(t, f, spec.ID)
	checkSize(t, f, spec.ID, c, 1, 256)
	realShell(t, c, "sleep 4343 >/dev/null 2>&1 & echo $! > /run/pid")
	alive := func(c *guest.Client) {
		t.Helper()
		if r := realShell(t, c, "kill -0 $(cat /run/pid)"); r.ExitCode != 0 {
			t.Fatalf("the programs of the guest ended: %+v", r)
		}
	}

	// A burst shows the guest more CPUs, and LimitCPU alone gives them time.
	if n, err := f.BurstCPUs(ctx, spec.ID, 8); err != nil || n != 2 {
		t.Fatalf("a burst of %d: %v", n, err)
	}
	if got := sizeNow(t, f, spec.ID, c); got.cpus != 2 || got.cpuMax != 1 {
		t.Fatalf("a burst before LimitCPU: %+v", got)
	}
	if err := f.LimitCPU(spec.ID, 2); err != nil {
		t.Fatal(err)
	}
	if got := sizeNow(t, f, spec.ID, c); got.cpus != 2 || got.cpuMax != 2 {
		t.Fatalf("a burst: %+v", got)
	}

	resize(spec.ID, 2, 1024)
	checkSize(t, f, spec.ID, c, 2, 1024)
	if r := realShell(t, c, fill); strings.TrimSpace(r.Stdout) != "400000000" {
		t.Fatalf("400 MB in a guest that grew to 1 GiB: %+v", r)
	}
	alive(c)

	// What is made of it has its size, and can be resized as well.
	var m *snapshot.Manifest
	step(t, "snapshot", func() (err error) { m, err = f.Snapshot(ctx, spec.ID, store, "s/"); return err })
	c = realFCGuest(t, f, spec.ID)
	grown := func(id string) Spec { return Spec{ID: id, VCPUs: 2, MemoryMiB: 1024, DiskMiB: 100} }
	step(t, "restore", func() error { _, err := f.Restore(ctx, grown("liveback"), store, m); return err })
	step(t, "fork", func() error { _, err := f.Fork(ctx, spec.ID, grown("livefork"), func() {}); return err })
	c = realFCGuest(t, f, spec.ID)
	for _, id := range []string{"liveback", "livefork", spec.ID} {
		c := realFCGuest(t, f, id)
		alive(c)
		if r := realShell(t, c, "wc -c < /mnt/m/f; tr -d x < /mnt/m/f | wc -c"); strings.Join(strings.Fields(r.Stdout), " ") != "400000000 0" {
			t.Fatalf("%s lost what was in the new memory: %+v", id, r)
		}
		checkSize(t, f, id, c, 2, 1024)
		realShell(t, c, empty)
		resize(id, 1, 256)
		checkSize(t, f, id, c, 1, 256)
		alive(c)
		resize(id, 2, 512)
		checkSize(t, f, id, c, 2, 512)
		if id != spec.ID {
			step(t, "destroy "+id, func() error { return f.Destroy(ctx, id) })
		}
	}
	// What it can't have while it runs, it is told, and nothing changes.
	for _, err := range []error{f.ResizeMemory(ctx, spec.ID, 128), f.ResizeMemory(ctx, spec.ID, 4096), f.ResizeCPUs(ctx, spec.ID, 3)} {
		if !errors.Is(err, ErrNoLiveResize) {
			t.Fatalf("a size beyond what the VM has: %v", err)
		}
	}
	checkSize(t, f, spec.ID, c, 2, 512)

	// The next one of the size comes from a template snapshot, which has the same
	// device and the same spare CPU.
	warmSize(t, f, Spec{VCPUs: 1, MemoryMiB: 256, DiskMiB: 100})
	step(t, "create from the template snapshot", func() error {
		in, err := f.Create(ctx, Spec{ID: "livewarm", VCPUs: 1, MemoryMiB: 256, DiskMiB: 100})
		if err == nil && !in.GuestTold {
			err = errors.New("it booted, it was not restored")
		}
		return err
	})
	c = realFCGuest(t, f, "livewarm")
	checkSize(t, f, "livewarm", c, 1, 256)
	resize("livewarm", 2, 1024)
	checkSize(t, f, "livewarm", c, 2, 1024)
	if r := realShell(t, c, fill); strings.TrimSpace(r.Stdout) != "400000000" {
		t.Fatalf("400 MB in a restored guest that grew: %+v", r)
	}
}

// TestRealFirecrackerToolchain: the sandboxes of a template read one file of the
// host, which none of them can write, and a snapshot needs that file.
func TestRealFirecrackerToolchain(t *testing.T) {
	tool := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)
	f := liveFirecracker(t, tool)
	ctx := t.Context()
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(f.TemplatesDir, "base", toolchainFile)
	before, err := os.ReadFile(image)
	if err != nil {
		t.Fatal(err)
	}
	var host syscall.Stat_t
	if err := syscall.Stat(image, &host); err != nil {
		t.Fatal(err)
	}
	spec := func(id string) Spec { return Spec{ID: id, MemoryMiB: 256, DiskMiB: 100} }
	check := func(id string) {
		t.Helper()
		c := realFCGuest(t, f, id)
		r := realShell(t, c, "awk '$2 == \"/opt/safepit-toolchain\" {print $1, $3, $4}' /proc/mounts; wc -c < /opt/safepit-toolchain/tool; head -c 16 /opt/safepit-toolchain/tool")
		t.Logf("%s: %s", id, r.Stdout)
		mount, rest, _ := strings.Cut(r.Stdout, "\n")
		if !strings.HasPrefix(mount, "/dev/pmem0 ext4 ro,") || !strings.Contains(mount, "dax") || strings.Join(strings.Fields(rest), " ") != "16777216 0123456789abcdef" {
			t.Fatalf("%s: %+v", id, r)
		}
		// Not even root of the guest writes it.
		if r := realShell(t, c, "echo x > /opt/safepit-toolchain/tool || mount -o remount,rw /opt/safepit-toolchain || dd if=/dev/zero of=/dev/pmem0 bs=4096 count=1 conv=fsync"); r.ExitCode == 0 {
			t.Fatalf("%s wrote the file that all share: %+v", id, r)
		}
		var st syscall.Stat_t
		if err := syscall.Stat(f.layout(id).hostPath(toolchainFile), &st); err != nil || st.Ino != host.Ino || st.Dev != host.Dev {
			t.Fatalf("%s has a file of its own: %+v %v", id, st, err)
		}
	}
	step(t, "create", func() error { _, err := f.Create(ctx, spec("tool")); return err })
	check("tool")
	var m *snapshot.Manifest
	step(t, "snapshot", func() (err error) { m, err = f.Snapshot(ctx, "tool", store, "s/"); return err })
	step(t, "restore", func() error { _, err := f.Restore(ctx, spec("toolback"), store, m); return err })
	check("toolback")
	step(t, "fork", func() error { _, err := f.Fork(ctx, "tool", spec("toolfork"), func() {}); return err })
	check("toolfork")
	warmSize(t, f, spec(""))
	step(t, "create from the template snapshot", func() error {
		in, err := f.Create(ctx, spec("toolwarm"))
		if err == nil && !in.GuestTold {
			err = errors.New("it booted, it was not restored")
		}
		return err
	})
	check("toolwarm")

	if after, err := os.ReadFile(image); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the file of the node changed: %v", err)
	}
	// Another file of the same name is not the one it ran on.
	before[len(before)-1] ^= 1
	if err := errors.Join(os.Remove(image), os.WriteFile(image, before, 0o444)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Restore(context.WithoutCancel(ctx), spec("toolno"), store, m); err == nil || !strings.Contains(err.Error(), toolchainFile) {
		t.Fatalf("restored on another %s: %v", toolchainFile, err)
	}
}

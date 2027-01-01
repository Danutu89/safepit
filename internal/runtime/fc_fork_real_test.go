//go:build linux

package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// realFork is realFirecracker with our build of it. The tests for the official one
// are all the others.
func realFork(t *testing.T, opts Options) *Firecracker {
	t.Helper()
	f := realFirecracker(t, opts)
	if !f.fork() {
		t.Skipf("needs our build of Firecracker, this is %s", f.FirecrackerVersion)
	}
	return f
}

// A command that runs while its sandbox is saved and forked keeps the connection on
// which it answers. That of the copy leads nowhere, and a new one works at once.
func TestRealFirecrackerConnectionsOutliveSnapshots(t *testing.T) {
	f := realFork(t, Options{})
	d, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "talks", MemoryMiB: 128, DiskMiB: 100}
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		r   proto.ExecResult
		err error
	}
	for name, stop := range map[string]func() error{
		"snapshot, a store here":      func() error { _, err := f.Snapshot(t.Context(), spec.ID, d, "a/"); return err },
		"snapshot, a store elsewhere": func() error { _, err := f.Snapshot(t.Context(), spec.ID, remote{d}, "b/"); return err },
		"save":                        func() error { _, err := f.Save(t.Context(), spec.ID, remote{d}, "c/", SaveOptions{}); return err },
		"fork": func() error {
			copied := Spec{ID: "talksfork", MemoryMiB: 128, DiskMiB: 100}
			if _, err := f.Fork(t.Context(), spec.ID, copied, func() {}); err != nil {
				return err
			}
			if r := realShell(t, realFCGuest(t, f, copied.ID), "echo here"); r.Stdout != "here\n" {
				t.Errorf("the fork: %+v", r)
			}
			return f.Destroy(t.Context(), copied.ID)
		},
	} {
		answers := make(chan answer, 1)
		go func() {
			r, err := realFCGuest(t, f, spec.ID).Exec(t.Context(), proto.ExecRequest{Cwd: "/", Shell: "echo before; touch /dev/shm/began; while [ ! -e /dev/shm/go ]; do sleep 0.05; done; echo after"})
			answers <- answer{r, err}
		}()
		other := realFCGuest(t, f, spec.ID)
		realShell(t, other, "while [ ! -e /dev/shm/began ]; do sleep 0.02; done")
		step(t, name, stop)
		// Over the connection that was there before, too.
		if r := realShell(t, other, "touch /dev/shm/go"); r.ExitCode != 0 {
			t.Fatalf("%s: %+v", name, r)
		}
		select {
		case a := <-answers:
			if a.err != nil || a.r.Stdout != "before\nafter\n" {
				t.Errorf("%s: the command that ran meanwhile: %+v, %v", name, a.r, a.err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: the command that ran meanwhile never answered", name)
		}
		realShell(t, other, "rm /dev/shm/began /dev/shm/go")
	}
}

// What the node reads from the VMM is what the VMM writes in a file of all of its
// memory, and a sandbox made from it has what the first one had.
func TestRealFirecrackerMemoryIsReadFromTheVMM(t *testing.T) {
	f := realFork(t, Options{})
	d, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "read", MemoryMiB: 1024, DiskMiB: 200}
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	user := memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}
	user.fill(384)
	user.sh("free some", "rm /dev/shm/b10[34]")
	in, err := f.get(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	f.readMemory = func(ctx context.Context, pid int, regions []uffdRegion, size int64, room func(int64) error) (*os.File, error) {
		reads++
		from, used := time.Now(), int64(0)
		mem, err := captureMemory(ctx, pid, regions, size, func(n int64) error { used = n; return room(n) })
		if err != nil {
			t.Errorf("read: %v", err)
			return nil, err
		}
		t.Logf("%d of %d MiB read in %s", used>>20, size>>20, time.Since(from).Round(time.Millisecond))
		if reads > 1 {
			// The VMM has read all of it for the file below, so the kernel lists pages
			// of zeros too, up to every one.
			return mem, nil
		}
		if used >= size {
			t.Error("all of the memory counts as used")
		}
		sameAsTheVMM(t, f, spec.ID, mem, size)
		return mem, nil
	}
	var m *snapshot.Manifest
	step(t, "snapshot", func() (err error) { m, err = f.Snapshot(t.Context(), spec.ID, remote{d}, "s/"); return err })
	step(t, "snapshot again", func() error { _, err := f.Snapshot(t.Context(), spec.ID, remote{d}, "again/"); return err })
	if reads != 2 {
		t.Errorf("the memory was read %d times, want 2", reads)
	}
	if left, _ := filepath.Glob(filepath.Join(in.layout.dir, "snap.*")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	user.sh("the source goes on", "cmp -i 3 /dev/shm/seed /dev/shm/b105")
	copied := Spec{ID: "readcopy", MemoryMiB: spec.MemoryMiB, DiskMiB: spec.DiskMiB}
	step(t, "restore", func() error { _, err := f.Restore(t.Context(), copied, d, m); return err })
	c := memoryUser{t, realFCGuest(t, f, copied.ID), copied.ID}
	c.check(3 * 64)
	c.sh("the last block", "cmp -i 3 /dev/shm/seed /dev/shm/b105 && [ ! -e /dev/shm/b103 ]")
	testNothingLeftOut(t, f, spec.ID)
}

// sameAsTheVMM compares what was read from a paused VM with the file that its VMM
// writes of the same moment.
func sameAsTheVMM(t *testing.T, f *Firecracker, id string, mem *os.File, size int64) {
	t.Helper()
	in, api, err := f.apiFor(id)
	if err != nil {
		t.Error(err)
		return
	}
	defer f.roomForMemoryFile(in)()
	full := in.layout.hostPath("full.mem")
	defer os.Remove(full)
	defer os.Remove(in.layout.hostPath("full.state"))
	from := time.Now()
	if err := api.put(t.Context(), "/snapshot/create", fcSnapshotCreate{SnapshotType: "Full", SnapshotPath: in.layout.vmmPath("full.state"), MemFilePath: in.layout.vmmPath("full.mem"), KeepVsock: true}); err != nil {
		t.Errorf("the memory file of the VMM: %v", err)
		return
	}
	t.Logf("the VMM wrote its file in %s", time.Since(from).Round(time.Millisecond))
	sameBytes(t, full, io.NewSectionReader(mem, 0, size))
}

// The same of a VM that grew while it runs, and could grow more: what it has not is a
// hole in its memory. The copy has all that the first one had, and can grow too.
func TestRealFirecrackerMemoryOfAGrownVMIsRead(t *testing.T) {
	f := liveFirecracker(t, []byte("tool\n"))
	if !f.fork() {
		t.Skipf("needs our build of Firecracker, this is %s", f.FirecrackerVersion)
	}
	d, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "grown", VCPUs: 1, MemoryMiB: 256, DiskMiB: 200}
	step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
	step(t, "grow", func() error { return f.ResizeMemory(t.Context(), spec.ID, 640) })
	user := memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}
	user.fill(320)
	reads := 0
	f.readMemory = func(ctx context.Context, pid int, regions []uffdRegion, size int64, room func(int64) error) (*os.File, error) {
		reads++
		mem, err := captureMemory(ctx, pid, regions, size, room)
		if err != nil {
			t.Errorf("read: %v", err)
			return nil, err
		}
		t.Logf("%d regions, %d MiB", len(regions), size>>20)
		sameAsTheVMM(t, f, spec.ID, mem, size)
		return mem, nil
	}
	var m *snapshot.Manifest
	step(t, "snapshot", func() (err error) { m, err = f.Snapshot(t.Context(), spec.ID, remote{d}, "s/"); return err })
	if reads != 1 {
		t.Errorf("the memory was read %d times, want once", reads)
	}
	user.check(320)
	copied := Spec{ID: "growncopy", VCPUs: 1, MemoryMiB: 640, DiskMiB: 200}
	step(t, "restore", func() error { _, err := f.Restore(t.Context(), copied, d, m); return err })
	c := memoryUser{t, realFCGuest(t, f, copied.ID), copied.ID}
	c.check(320)
	step(t, "grow the copy", func() error { return f.ResizeMemory(t.Context(), copied.ID, 1024) })
	checkSize(t, f, copied.ID, c.c, 1, 1024)
	c.check(320)
}

func sameBytes(t *testing.T, path string, got io.Reader) {
	t.Helper()
	want, err := os.Open(path)
	if err != nil {
		t.Error(err)
		return
	}
	defer want.Close()
	a, b := make([]byte, 1<<20), make([]byte, 1<<20)
	for off := int64(0); ; off += int64(len(a)) {
		n, errA := io.ReadFull(want, a)
		k, errB := io.ReadFull(got, b)
		if n != k || !bytes.Equal(a[:n], b[:k]) {
			t.Errorf("the memory differs in the MiB at %#x (%d and %d bytes)", off, n, k)
			return
		}
		if errA != nil || errB != nil {
			if !errors.Is(errA, errB) {
				t.Errorf("%v and %v", errA, errB)
			}
			return
		}
	}
}

// A sandbox that wakes on a node with nothing of it runs while the store still keeps
// back all of its memory and disk but what the guest waits for.
func TestRealFirecrackerDiskComesLater(t *testing.T) {
	f := realFork(t, Options{})
	waitWarm(t, f)
	if !f.pagesMemory() {
		t.Fatal("this machine can't bring memory later")
	}
	bucket, open := newFakeS3(t)
	spec := Spec{ID: "lazydisk", MemoryMiB: 512, DiskMiB: 1024}
	step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
	defer f.Destroy(context.Background(), spec.ID)
	sh := func(what, script string) string {
		return memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}.sh(what, script)
	}
	sh("write files", `set -e; cd /root; for i in one two three four; do head -c 24M /dev/urandom > $i; done
		sha256sum one two three four > sums; sync; echo 3 > /proc/sys/vm/drop_caches`)
	sleep := func() (m *snapshot.Manifest) {
		t.Helper()
		step(t, "hibernate", func() (err error) {
			m, err = f.Hibernate(t.Context(), spec.ID, open(), "sandboxes/"+spec.ID+"/hibernate/")
			return err
		})
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := sleep()

	free := make(chan struct{})
	release := sync.OnceFunc(func() { close(free) })
	defer release()
	var held, single atomic.Int64
	bucket.mu.Lock()
	bucket.delay = 5 * time.Millisecond
	bucket.holdBig = func(n int) {
		if n <= 2<<20 { // a block that somebody waits for (1 MiB and its frame), or a small pack
			single.Add(1)
			return
		}
		held.Add(1)
		<-free
	}
	bucket.mu.Unlock()
	own := spec
	own.OwnSnapshot = true
	step(t, "wake", func() error { _, err := f.Wake(t.Context(), own, open(), m); return err })
	in, err := f.get(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	table := in.layout.hostPath("rootfs.ext4" + arrivingSuffix)
	if !in.disk.pending() {
		t.Fatal("its disk was there before it ran")
	}
	sh("read a file of a disk that is not there", "set -e; cd /root; grep three sums > /dev/shm/three; sha256sum -c /dev/shm/three")
	sh("write", "set -e; cd /root; head -c 8M /dev/urandom > new; sha256sum new >> sums; rm two; sed -i /two/d sums; sync")
	if _, err := os.Stat(table); err != nil || !in.disk.pending() {
		t.Errorf("the disk was whole before the store gave it: %v", err)
	}
	t.Logf("%d downloads kept back, %d answered", held.Load(), single.Load())
	release()
	step(t, "the rest", func() error { return f.WaitMemory(t.Context(), spec.ID) })
	if _, err := os.Lstat(table); err == nil {
		t.Error("the table is left")
	}
	check := func() {
		t.Helper()
		sh("check the files", `set -e; cd /root; echo 3 > /proc/sys/vm/drop_caches; cat sums; [ "$(wc -l < sums)" = 4 ]; sha256sum -c sums`)
		if out := sh("the kernel", "dmesg | grep -iE 'ext4.*error|i/o error|blocked for' || true"); out != "" {
			t.Errorf("the guest kernel says: %s", out)
		}
	}
	check()
	// The disk that came late is as good as any: it is stored and wakes again, and the
	// file system is whole.
	m = sleep()
	step(t, "wake again", func() error { _, err := f.Wake(t.Context(), own, open(), m); return err })
	check()
	if err := f.WaitMemory(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.Pause(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(t.TempDir(), "disk")
	if err := cloneOrCopy(in.layout.hostPath("rootfs.ext4"), disk); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("e2fsck", "-fy", disk).CombinedOutput(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 { // 1: it was mounted, and its journal was run
			t.Errorf("e2fsck: %v: %s", err, out)
		}
	}
}

// A volume is a disk of its own that a sandbox gets while it runs, and that another
// one takes over with what is on it.
func TestRealFirecrackerVolumes(t *testing.T) {
	f := realFork(t, Options{})
	f.VolumeSlots = 2
	dir, err := os.MkdirTemp(filepath.Dir(f.DataDir), "volumes")
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "data.img")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, 64<<20); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", image).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
	for _, id := range []string{"vol1", "vol2", "vol3"} {
		if id == "vol3" { // made from the template snapshot, which has the places too
			waitWarm(t, f)
		}
		step(t, "create "+id, func() error { _, err := f.Create(t.Context(), Spec{ID: id, MemoryMiB: 128, DiskMiB: 100}); return err })
	}
	use := func(id, drive, dev, script string) {
		t.Helper()
		sh := func(what, script string) string { return memoryUser{t, realFCGuest(t, f, id), id}.sh(what, script) }
		if out := sh("an empty place", "cat /sys/block/"+dev+"/size"); out != "0\n" {
			t.Fatalf("%s has %s sectors before", dev, out)
		}
		step(t, "attach to "+id, func() error { return f.AttachDrive(t.Context(), id, drive, image) })
		sh("use it", "set -e; for i in $(seq 100); do [ $(cat /sys/block/"+dev+"/size) = 131072 ] && break; sleep 0.02; done; mkdir -p /vol; mount /dev/"+dev+" /vol; "+script+"; umount /vol")
		if _, err := f.Fork(t.Context(), id, Spec{ID: "volrefused", MemoryMiB: 128, DiskMiB: 100}, func() {}); !errors.Is(err, errInUse) {
			t.Errorf("a fork with a volume: %v", err)
		}
		step(t, "detach from "+id, func() error { return f.DetachDrive(t.Context(), id, drive) })
		sh("the place is empty", "for i in $(seq 100); do [ $(cat /sys/block/"+dev+"/size) = 0 ] && exit; sleep 0.02; done; exit 1")
		if st, err := os.Stat(image); err != nil || !st.Mode().IsRegular() {
			t.Fatal(err)
		}
	}
	use("vol1", "volume1", "vdb", "echo from vol1 > /vol/a")
	use("vol2", "volume2", "vdc", "grep -q vol1 /vol/a; echo from vol2 > /vol/b")
	use("vol1", "volume2", "vdc", "grep -q vol2 /vol/b")
	use("vol3", "volume1", "vdb", "cat /vol/a /vol/b | grep -c vol | grep -qx 2")
	if out, err := exec.Command("e2fsck", "-fn", image).CombinedOutput(); err != nil {
		t.Errorf("e2fsck: %v: %s", err, out)
	}
	step(t, "fork", func() error {
		_, err := f.Fork(t.Context(), "vol1", Spec{ID: "volfork", MemoryMiB: 128, DiskMiB: 100}, func() {})
		return err
	})
	use("volfork", "volume1", "vdb", "grep -q vol1 /vol/a")
}

// Without the page cache of the host under the disk of the guest, its file system is
// the same, also after a snapshot, and what the guest deletes still goes back.
func TestRealFirecrackerDirectIO(t *testing.T) {
	for name, opts := range map[string]Options{"page cache": {}, "direct": {DirectIO: true}} {
		t.Run(name, func(t *testing.T) {
			f := realFork(t, opts)
			d, err := snapshot.NewDisk(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			spec := Spec{ID: "direct", MemoryMiB: 256, DiskMiB: 600}
			step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
			u := memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}
			t.Logf("sectors of %s bytes", strings.TrimSpace(u.sh("sector size", "cat /sys/block/vda/queue/logical_block_size")))
			u.sh("write", `set -e; cd /root; head -c 200M /dev/urandom > big; sha256sum big > sum; sync
				echo 3 > /proc/sys/vm/drop_caches; sha256sum -c sum`)
			disk := f.layout(spec.ID).hostPath("rootfs.ext4")
			before := onHostMiB(t, disk)
			u.sh("write and delete a file", "set -e; cd /root; cp big other; sync; rm other; sync; fstrim /; sha256sum -c sum")
			if after := onHostMiB(t, disk); after > before+50 {
				t.Errorf("the disk holds %d MiB, %d before", after, before)
			}
			var m *snapshot.Manifest
			step(t, "snapshot", func() (err error) { m, err = f.Snapshot(t.Context(), spec.ID, d, "s/"); return err })
			copied := spec
			copied.ID = "directcopy"
			step(t, "restore", func() error { _, err := f.Restore(t.Context(), copied, d, m); return err })
			for _, id := range []string{spec.ID, copied.ID} {
				memoryUser{t, realFCGuest(t, f, id), id}.sh("check", "set -e; echo 3 > /proc/sys/vm/drop_caches; cd /root; sha256sum -c sum; ! dmesg | grep -iE 'ext4.*error|i/o error'")
			}
		})
	}
}

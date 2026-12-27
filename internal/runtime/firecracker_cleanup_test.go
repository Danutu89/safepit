package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// fakeFirecracker is a runtime with a fake VMM whose guest only answers
// /healthz.
func fakeFirecracker(t *testing.T) (*Firecracker, *fakeVMMCtl) {
	t.Helper()
	base := shortTempDir(t, "spfc-")
	tmpl := filepath.Join(base, "templates", "base")
	if err := os.MkdirAll(tmpl, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(base, "vmlinux"), filepath.Join(tmpl, "rootfs.ext4")} {
		if err := os.WriteFile(p, []byte("CONTENT"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctl := &fakeVMMCtl{guest: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}
	f := &Firecracker{
		Binary:       "/usr/bin/firecracker",
		KernelPath:   filepath.Join(base, "vmlinux"),
		TemplatesDir: filepath.Join(base, "templates"),
		DataDir:      filepath.Join(base, "vms"),
		StartVMM:     ctl.start,
	}
	t.Cleanup(func() { f.Close() })
	return f, ctl
}

func wantNoEntries(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("%s is left in %s", e.Name(), dir)
	}
}

// The node opens the egress socket before it creates or restores a sandbox.
// Whatever refuses the sandbox afterwards must also remove that directory.
func TestFirecrackerRefusedSandboxLeavesNothing(t *testing.T) {
	f, _ := fakeFirecracker(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, start := range map[string]func(id string) error{
		"template": func(id string) error {
			_, err := f.Create(t.Context(), Spec{ID: id, Template: "missing"})
			return err
		},
		"nil-manifest": func(id string) error {
			_, err := f.Restore(t.Context(), Spec{ID: id}, store, nil)
			return err
		},
		"runtime": func(id string) error {
			_, err := f.Restore(t.Context(), Spec{ID: id}, store, &snapshot.Manifest{Runtime: "gvisor"})
			return err
		},
		"parts": func(id string) error {
			_, err := f.Restore(t.Context(), Spec{ID: id}, store, &snapshot.Manifest{Runtime: "firecracker"})
			return err
		},
	} {
		ln, err := f.EgressListen(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := start(name); err == nil {
			t.Errorf("%s: accepted", name)
		}
		ln.Close()
	}
	wantNoEntries(t, f.DataDir)

	for _, id := range []string{"", "..", "a/b", "a b", "a\nb"} {
		if ln, err := f.EgressListen(id); err == nil {
			ln.Close()
			t.Errorf("egress socket for the id %q", id)
		}
	}
}

func TestFirecrackerDuplicateCreateKeepsTheFirst(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.Create(context.Background(), Spec{ID: "same", DiskMiB: 1})
		}()
	}
	wg.Wait()
	created := 0
	for _, err := range errs {
		if err == nil {
			created++
		}
	}
	if n := len(ctl.vmmsCopy()); created != 1 || n != 1 {
		t.Fatalf("%d creates succeeded and %d VMMs started, want 1 and 1: %v", created, n, errs)
	}
	if conn, err := f.Dial(t.Context(), "same", 10000); err != nil {
		t.Fatalf("the sandbox that was created is gone: %v", err)
	} else {
		conn.Close()
	}
}

func TestFirecrackerDestroyCanBeRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(f.DataDir, "sb1", "stuck")
	if err := os.MkdirAll(filepath.Join(stuck, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(stuck, 0o700) })
	if err := f.Destroy(t.Context(), "sb1"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("destroy with files it cannot delete: %v", err)
	}
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatalf("second destroy: %v", err)
	}
	wantNoEntries(t, f.DataDir)
}

func TestFirecrackerSnapshotKeepsAPausedVMPaused(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := f.Snapshot(t.Context(), "sb1", store, "p/"); err != nil {
		t.Fatal(err)
	}
	for _, c := range ctl.takeCalls() {
		if c.Method == http.MethodPatch {
			t.Errorf("the snapshot changed the state of a paused VM: %s %s", c.Path, c.Body)
		}
	}
	if err := f.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := f.Snapshot(t.Context(), "sb1", store, "p/"); err != nil {
		t.Fatal(err)
	}
	if calls := ctl.takeCalls(); len(calls) != 3 || calls[0].Method != http.MethodPatch || calls[2].Method != http.MethodPatch {
		t.Errorf("a running VM must be paused, then resumed: %v", calls)
	}
}

type fullStore struct{ snapshot.SnapshotStore }

func (fullStore) Put(context.Context, string, io.Reader) (int64, error) {
	return 0, errors.New("store is full")
}

// The memory of a sandbox may be gigabytes: a snapshot that fails must not
// leave it on the node's disk.
func TestFirecrackerFailedSnapshotLeavesNoFiles(t *testing.T) {
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Snapshot(t.Context(), "sb1", fullStore{}, "p/"); err == nil {
		t.Fatal("snapshot in a full store succeeded")
	}
	left, err := filepath.Glob(filepath.Join(f.DataDir, "sb1", "snap.*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
}

// Cutting an ext4 image below its size destroys the filesystem.
func TestFirecrackerDiskNeverSmallerThanTemplate(t *testing.T) {
	f, _ := fakeFirecracker(t)
	tmpl := filepath.Join(f.TemplatesDir, "base", "rootfs.ext4")
	if err := os.Truncate(tmpl, 3<<20); err != nil {
		t.Fatal(err)
	}
	for id, c := range map[string]struct{ disk, want int64 }{"small": {1, 3 << 20}, "big": {5, 5 << 20}} {
		if _, err := f.Create(t.Context(), Spec{ID: id, DiskMiB: int(c.disk)}); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(filepath.Join(f.DataDir, id, "rootfs.ext4"))
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() != c.want {
			t.Errorf("%s: disk is %d bytes, want %d", id, st.Size(), c.want)
		}
	}
}

// Only the node may read a sandbox's disk and memory.
func TestFirecrackerFilesArePrivate(t *testing.T) {
	f, _ := fakeFirecracker(t)
	ln, err := f.EgressListen("sb1")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sb1", "sb1/rootfs.ext4"} {
		st, err := os.Stat(filepath.Join(f.DataDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", name, st.Mode())
		}
	}
}

// A VMM that exits must fail the create at once, with what it said, and the
// guest's console must not flow into the node's log.
func TestFirecrackerExitedVMM(t *testing.T) {
	f, _ := fakeFirecracker(t)
	f.StartVMM = nil
	f.Binary = filepath.Join(t.TempDir(), "firecracker")
	if err := os.WriteFile(f.Binary, []byte("#!/bin/sh\necho kernel panic: no init\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1})
	if err == nil || !strings.Contains(err.Error(), "kernel panic: no init") || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("error: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	wantNoEntries(t, f.DataDir)
}

// The VMM and runsc run in the sandbox's directory, so a path relative to the
// node's own directory means something else to them.
func TestOpenMakesDataDirAbsolute(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("gVisor needs Linux")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "runsc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Chdir(t.TempDir())
	rt, err := Open("gvisor", "data", Options{})
	if err != nil {
		t.Fatal(err)
	}
	g := rt.(*GVisor)
	if !filepath.IsAbs(g.DataDir) || !filepath.IsAbs(g.TemplatesDir) {
		t.Errorf("relative directories: %s %s", g.DataDir, g.TemplatesDir)
	}
}

func TestFirecrackerRestoreFromRelativeStore(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	t.Chdir(t.TempDir())
	store, err := snapshot.NewDisk("snapshots")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "sb1", store, "p/")
	if err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := f.Restore(t.Context(), Spec{ID: "sb2"}, store, m); err != nil {
		t.Fatal(err)
	}
	var load fcSnapshotLoad
	if err := json.Unmarshal([]byte(ctl.takeCalls()[0].Body), &load); err != nil {
		t.Fatal(err)
	}
	for name, blob := range map[string]string{load.MemBackend.BackendPath: "mem", load.SnapshotPath: "vmstate"} {
		checkVMMFile(t, f, "sb2", name, filepath.Join("snapshots", "p", blob))
	}
}

// checkVMMFile checks what the VMM of a sandbox finds at a path it was given,
// which it opens from the sandbox dir.
func checkVMMFile(t *testing.T, f *Firecracker, id, path, want string) {
	t.Helper()
	if !filepath.IsAbs(path) {
		path = filepath.Join(f.DataDir, id, path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("the VMM would not find its file: %v", err)
		return
	}
	if w, err := os.ReadFile(want); err != nil || len(w) == 0 || !bytes.Equal(got, w) {
		t.Errorf("%s: %q, want %q (%v)", path, got, w, err)
	}
}

// oneFileCache is a remote store whose local cache only has room for one blob.
type oneFileCache struct {
	*snapshot.Disk
	cache string
}

func (c oneFileCache) LocalPath(key string) (string, error) {
	if err := os.RemoveAll(c.cache); err != nil {
		return "", err
	}
	src, err := c.Disk.LocalPath(key)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(c.cache, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(c.cache, filepath.Base(key))
	return p, os.WriteFile(p, b, 0o600)
}

// The parts of a snapshot are fetched one after the other: the memory must
// still be there for the VMM when the last one is in.
func TestFirecrackerRestoreOutlivesASmallCache(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := oneFileCache{disk, filepath.Join(t.TempDir(), "cache")}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "sb1", store, "p/")
	if err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := f.Restore(t.Context(), Spec{ID: "sb2"}, store, m); err != nil {
		t.Fatal(err)
	}
	var load fcSnapshotLoad
	if err := json.Unmarshal([]byte(ctl.takeCalls()[0].Body), &load); err != nil {
		t.Fatal(err)
	}
	checkVMMFile(t, f, "sb2", load.MemBackend.BackendPath, filepath.Join(disk.Dir, "p", "mem"))
	checkVMMFile(t, f, "sb2", load.SnapshotPath, filepath.Join(disk.Dir, "p", "vmstate"))
}

// goneCache evicts what it hands out before the caller gets to use it, as
// another restore can on a node with a small cache.
type goneCache struct{ *snapshot.Disk }

func (c goneCache) LocalPath(key string) (string, error) {
	return filepath.Join(c.Dir, "evicted", filepath.Base(key)), nil
}

func TestFirecrackerRestoreReadsWhatTheCacheEvicted(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "sb1", disk, "p/")
	if err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := f.Restore(t.Context(), Spec{ID: "sb2"}, goneCache{disk}, m); err != nil {
		t.Fatal(err)
	}
	var load fcSnapshotLoad
	if err := json.Unmarshal([]byte(ctl.takeCalls()[0].Body), &load); err != nil {
		t.Fatal(err)
	}
	checkVMMFile(t, f, "sb2", load.MemBackend.BackendPath, filepath.Join(disk.Dir, "p", "mem"))
	checkVMMFile(t, f, "sb2", load.SnapshotPath, filepath.Join(disk.Dir, "p", "vmstate"))
}

package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

var _ Hibernator = (*Firecracker)(nil)

// hibernationStore is a disk store on the file system of the VMs, as by default.
func hibernationStore(t *testing.T, f *Firecracker) *putCounter {
	t.Helper()
	d, err := snapshot.NewDisk(filepath.Join(filepath.Dir(f.DataDir), "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	return &putCounter{Disk: d}
}

// hibernatedSandbox makes sb1, whose guest wrote to its disk, and hibernates it.
func hibernatedSandbox(t *testing.T, f *Firecracker, ctl *fakeVMMCtl, st snapshot.SnapshotStore) *snapshot.Manifest {
	t.Helper()
	ctx := t.Context()
	if _, err := f.Create(ctx, Spec{ID: "sb1", Template: "base", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.layout("sb1").hostPath("rootfs.ext4"), []byte("WRITTEN BY THE GUEST"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	m, err := f.Hibernate(ctx, "sb1", st, "sandboxes/sb1/hibernate/")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func blobPath(t *testing.T, st snapshot.LocalPather, key string) string {
	t.Helper()
	p, err := st.LocalPath(key)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func sameFile(t *testing.T, a, b string) {
	t.Helper()
	sa, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := os.Lstat(b)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(sa, sb) {
		t.Fatalf("%s is not the file %s", a, b)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// On a disk store beside the VMs, hibernation gives the store the files that
// the VMM wrote and the disk of the sandbox: it copies nothing. They are the
// store's only once no VMM can write them any more.
func TestFirecrackerHibernateHandsOverTheFiles(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	st := hibernationStore(t, f)
	l := f.layout("sb1")
	m := hibernatedSandbox(t, f, ctl, st)

	if n := st.puts.Load(); n != 1 {
		t.Errorf("hibernation wrote %d blobs, want only the manifest", n)
	}
	for _, v := range ctl.vmmsCopy() {
		v.mu.Lock()
		dead := v.dead
		v.mu.Unlock()
		if !dead {
			t.Error("the VMM still runs after Hibernate: it could write the snapshot")
		}
	}
	rootfs := blobPath(t, st, m.Parts["rootfs"])
	sameFile(t, rootfs, l.hostPath("rootfs.ext4"))
	if got := readFile(t, rootfs); got != "WRITTEN BY THE GUEST" {
		t.Errorf("the snapshot's disk holds %q", got)
	}
	for part, want := range map[string]string{"mem": fakeMem, "vmstate": fakeVMState, "rootfs": ""} {
		p := blobPath(t, st, m.Parts[part])
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want a regular file of mode 0600", part, fi.Mode())
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && (int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid()) {
			t.Errorf("%s belongs to %d:%d, not to the node", part, st.Uid, st.Gid)
		}
		if want != "" && readFile(t, p) != want {
			t.Errorf("%s holds %q, want %q", part, readFile(t, p), want)
		}
	}
	// A request between the snapshot and the destroy finds no VM to resume: the
	// node wakes it from its snapshot instead.
	if err := f.Resume(t.Context(), "sb1"); err == nil {
		t.Error("resumed a VM whose VMM is gone")
	}
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, rootfs); got != "WRITTEN BY THE GUEST" {
		t.Errorf("after the destroy the snapshot's disk holds %q", got)
	}
}

// A wake takes the disk back from the store without copying it, and the guest
// runs on it.
func TestFirecrackerWakeTakesTheDiskBack(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	st := hibernationStore(t, f)
	m := hibernatedSandbox(t, f, ctl, st)
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	if _, err := f.Wake(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}, st, m); err != nil {
		t.Fatal(err)
	}
	sameFile(t, f.layout("sb1").hostPath("rootfs.ext4"), blobPath(t, st, m.Parts["rootfs"]))
	// The guest runs only once the node knows that the VM is whole.
	var load string
	resumed := false
	for _, c := range ctl.takeCalls() {
		switch c.Method + " " + c.Path {
		case "PUT /snapshot/load":
			load = c.Body
		case "PATCH /vm":
			resumed = resumed || strings.Contains(c.Body, "Resumed")
		}
	}
	if !strings.Contains(load, `"resume_vm":false`) || !resumed {
		t.Errorf("load %s, then resumed: %v", load, resumed)
	}
	// Hibernating it again hands over the same disk, which the key names already.
	if err := f.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if m, err := f.Hibernate(t.Context(), "sb1", st, "sandboxes/sb1/hibernate/"); err != nil {
		t.Fatal(err)
	} else {
		sameFile(t, f.layout("sb1").hostPath("rootfs.ext4"), blobPath(t, st, m.Parts["rootfs"]))
	}
	entries, err := os.ReadDir(filepath.Dir(blobPath(t, st, m.Parts["rootfs"])))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("the snapshot is %v, want mem, vmstate, rootfs and the manifest", names)
	}
}

// A wake that fails before the guest ran leaves the snapshot as it was, for the
// node to keep. One that fails after says that the snapshot was used.
func TestFirecrackerFailedWakeLeavesTheSnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse string
		used   bool
	}{
		"load":   {"/snapshot/load", false},
		"resume": {"/vm", true},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := fakeFirecracker(t)
			st := hibernationStore(t, f)
			m := hibernatedSandbox(t, f, ctl, st)
			if err := f.Destroy(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			rootfs := blobPath(t, st, m.Parts["rootfs"])
			ctl.refuse = func(path string) bool { return path == tc.refuse }
			_, err := f.Wake(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}, st, m)
			if err == nil {
				t.Fatal("woke up")
			}
			if used := errors.Is(err, ErrSnapshotUsed); used != tc.used {
				t.Fatalf("ErrSnapshotUsed: %v, want %v (%v)", used, tc.used, err)
			}
			wantNoEntries(t, f.DataDir)
			if tc.used {
				return
			}
			fi, err := os.Lstat(rootfs)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("the snapshot's disk is %v after the failed wake", fi.Mode())
			}
			if got := readFile(t, rootfs); got != "WRITTEN BY THE GUEST" {
				t.Errorf("the snapshot's disk holds %q", got)
			}
			ctl.refuse = nil
			if _, err := f.Wake(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}, st, m); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A fork of a hibernated sandbox runs on a copy: its source stays as it was.
func TestFirecrackerForkOfHibernatedLeavesTheSource(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	st := hibernationStore(t, f)
	m := hibernatedSandbox(t, f, ctl, st)
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Restore(t.Context(), Spec{ID: "sb2", Template: "base", DiskMiB: 1}, st, m); err != nil {
		t.Fatal(err)
	}
	child, rootfs := f.layout("sb2").hostPath("rootfs.ext4"), blobPath(t, st, m.Parts["rootfs"])
	if err := os.WriteFile(child, []byte("WRITTEN BY THE FORK"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, rootfs); got != "WRITTEN BY THE GUEST" {
		t.Errorf("the fork wrote to the disk of its source: %q", got)
	}
}

// A hibernation that fails before the VMM is gone leaves a paused VM, which a
// request can resume, and nothing of it in the store: its disk would change.
func TestFirecrackerFailedHibernationKeepsTheVM(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	st := &failingManifest{putCounter: hibernationStore(t, f)}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Hibernate(t.Context(), "sb1", st, "sandboxes/sb1/hibernate/"); err == nil {
		t.Fatal("hibernated without a manifest")
	}
	if list, _ := st.List(t.Context(), ""); len(list) != 0 {
		t.Errorf("left in the store: %+v", list)
	}
	for _, v := range ctl.vmmsCopy() {
		v.mu.Lock()
		dead := v.dead
		v.mu.Unlock()
		if dead {
			t.Fatal("the VMM is gone")
		}
	}
	if err := f.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
}

type failingManifest struct{ *putCounter }

func (s *failingManifest) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if strings.HasSuffix(key, "manifest.json") {
		return 0, errors.New("disk full")
	}
	return s.putCounter.Put(ctx, key, r)
}

// Across file systems, and with a store that is not on the node's disk, the
// files are copied as by Snapshot.
func TestFirecrackerHibernateCopiesElsewhere(t *testing.T) {
	for name, store := range map[string]func(*putCounter) snapshot.SnapshotStore{
		"other file system": func(d *putCounter) snapshot.SnapshotStore { return &crossDevice{d} },
		"remote":            func(d *putCounter) snapshot.SnapshotStore { return remoteStore{d} },
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := fakeFirecracker(t)
			d := hibernationStore(t, f)
			m := hibernatedSandbox(t, f, ctl, store(d))
			if n := d.puts.Load(); n != 4 {
				t.Errorf("hibernation wrote %d blobs, want 4", n)
			}
			rootfs := blobPath(t, d, m.Parts["rootfs"])
			if err := os.WriteFile(f.layout("sb1").hostPath("rootfs.ext4"), []byte("LATER"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, rootfs); got != "WRITTEN BY THE GUEST" {
				t.Errorf("the snapshot's disk holds %q", got)
			}
			if err := f.Destroy(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if name == "other file system" {
				return // a wake there can't link either, which the test can't fake
			}
			if _, err := f.Wake(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}, store(d), m); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.layout("sb1").hostPath("rootfs.ext4"), []byte("AFTER THE WAKE"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, rootfs); got != "WRITTEN BY THE GUEST" {
				t.Errorf("the guest wrote to the snapshot's disk: %q", got)
			}
		})
	}
}

// crossDevice is a disk store on another file system than the VMs.
type crossDevice struct{ *putCounter }

func (s *crossDevice) Link(key, path string) error {
	return &os.LinkError{Op: "link", Old: path, New: key, Err: syscall.EXDEV}
}

// remoteStore hides that the blobs are on this disk, as S3 does.
type remoteStore struct{ d *putCounter }

func (s remoteStore) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	return s.d.Put(ctx, key, r)
}
func (s remoteStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.d.Get(ctx, key)
}
func (s remoteStore) Stat(ctx context.Context, key string) (snapshot.Info, error) {
	return s.d.Stat(ctx, key)
}
func (s remoteStore) Delete(ctx context.Context, key string) error {
	return s.d.Delete(ctx, key)
}
func (s remoteStore) List(ctx context.Context, prefix string) ([]snapshot.Info, error) {
	return s.d.List(ctx, prefix)
}

// A VMM that was broken into owns its jail, and may put a symlink where the
// node expects the disk: the store gets no link to a host file.
func TestFirecrackerHibernateTakesOnlyRegularFiles(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	st := hibernationStore(t, f)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("HOST"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	rootfs := f.layout("sb1").hostPath("rootfs.ext4")
	ctl.refuse = func(path string) bool {
		if path == "/snapshot/create" {
			os.Remove(rootfs)
			if err := os.Symlink(secret, rootfs); err != nil {
				t.Error(err)
			}
		}
		return false
	}
	if _, err := f.Hibernate(t.Context(), "sb1", st, "sandboxes/sb1/hibernate/"); err == nil {
		t.Error("hibernated a disk that is a symlink")
	}
	err := filepath.WalkDir(st.Dir, func(p string, e os.DirEntry, err error) error {
		if err == nil && e.Type()&os.ModeSymlink != 0 {
			t.Errorf("the store has a symlink: %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// With the jailer, the disk is the VMM's user's while the guest runs on it,
// and the node's while it is a snapshot.
func TestFirecrackerJailedHibernateAndWake(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	f.Jailer = "/usr/bin/jailer"
	f.JailerUID, f.JailerGID = os.Getuid(), os.Getgid()
	f.JailerChrootBase = f.DataDir
	f.CgroupRoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(f.CgroupRoot, "firecracker", "sb1"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := hibernationStore(t, f)
	ln, err := f.EgressListen("sb1")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	m := hibernatedSandbox(t, f, ctl, st)
	if n := st.puts.Load(); n != 1 {
		t.Errorf("hibernation wrote %d blobs, want only the manifest", n)
	}
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.CgroupRoot, "firecracker", "sb1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Wake(t.Context(), Spec{ID: "sb1", Template: "base", DiskMiB: 1}, st, m); err != nil {
		t.Fatal(err)
	}
	sameFile(t, f.layout("sb1").hostPath("rootfs.ext4"), blobPath(t, st, m.Parts["rootfs"]))
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
}

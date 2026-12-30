//go:build linux

package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// needMkfs skips a test on a machine without e2fsprogs.
func needMkfs(t *testing.T) {
	t.Helper()
	if _, err := findTool("mkfs.ext4"); err != nil {
		t.Skip("no mkfs.ext4")
	}
}

func links(t *testing.T, path string) uint64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(st.Sys().(*syscall.Stat_t).Nlink)
}

func wantErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func siteVolume(id string) Spec {
	return Spec{ID: id, DiskMiB: 1, MemoryMiB: 256, Volumes: []Volume{{ID: "vol1", Path: "/data"}}}
}

// The disk of a volume is an ordinary ext4 image, that ordinary tools can read
// and write.
func TestVolumeIsAPlainExt4Image(t *testing.T) {
	needMkfs(t)
	f, _ := fakeFirecracker(t)
	if err := f.CreateVolume(t.Context(), "vol1", 64); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.DataDir, ".volumes", "vol1.ext4")
	st, err := os.Stat(p)
	if err != nil || st.Size() != 64<<20 || st.Mode().Perm() != 0o600 {
		t.Fatalf("%+v, %v", st, err)
	}
	if dir, err := os.Stat(filepath.Dir(p)); err != nil || dir.Mode().Perm() != 0o700 {
		t.Fatalf("others can enter the directory of the volumes: %v, %v", dir.Mode(), err)
	}
	if err := f.CreateVolume(t.Context(), "vol1", 64); err == nil {
		t.Fatal("made over another one")
	}
	debugfs, err := findTool("debugfs")
	if err != nil {
		t.Skip("no debugfs")
	}
	src := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(src, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(debugfs, "-w", "-R", "write "+src+" index.html", p).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := f.GrowVolume("vol1", 128); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Size() != 128<<20 {
		t.Fatalf("%d bytes after growing", st.Size())
	}
	if err := f.GrowVolume("vol1", 64); err != nil { // never cuts
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Size() != 128<<20 {
		t.Fatal("it was cut")
	}
	if out, _ := exec.Command(debugfs, "-R", "cat index.html", p).Output(); string(out) != "kept" {
		t.Fatalf("read %q", out)
	}
	if entries, _ := os.ReadDir(filepath.Dir(p)); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestVolumeNeedsAnID(t *testing.T) {
	f, _ := fakeFirecracker(t)
	for _, id := range []string{"", "../x", "a/b", ".hidden", "-x"} {
		if f.CreateVolume(t.Context(), id, 64) == nil || f.GrowVolume(id, 64) == nil || f.DeleteVolume(id) == nil {
			t.Errorf("%q is accepted", id)
		}
	}
}

func TestVolumeDriveAndOneWriter(t *testing.T) {
	needMkfs(t)
	f, ctl := fakeFirecracker(t)
	f.FirecrackerVersion = "Firecracker v1.17.0"
	p := filepath.Join(f.DataDir, ".volumes", "vol1.ext4")
	_, err := f.Create(t.Context(), siteVolume("sb1"))
	wantErr(t, "no volume yet", err, ErrNoVolume)
	if err := f.CreateVolume(t.Context(), "vol1", 64); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), siteVolume("sb1")); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, c := range ctl.takeCalls() {
		paths = append(paths, c.Path)
		if c.Path == "/drives/volume0" {
			assertJSON(t, c.Body, `{"drive_id":"volume0","path_on_host":"volume0.ext4","is_root_device":false,"is_read_only":false,"io_engine":"Sync","discard":true,"cache_type":"Writeback"}`)
		}
		if c.Path == "/drives/rootfs" && strings.Contains(c.Body, "cache_type") {
			t.Errorf("the root disk: %s", c.Body)
		}
	}
	if i := slices.Index(paths, "/drives/volume0"); i < 1 || paths[i-1] != "/drives/rootfs" || slices.Index(paths, "/actions") < i {
		t.Fatalf("calls: %v", paths)
	}
	if links(t, p) != 2 {
		t.Fatal("the VM has a copy, not the volume")
	}

	// Nobody else gets it, and nothing happens to it.
	_, err = f.Create(t.Context(), siteVolume("sb2"))
	wantErr(t, "a second sandbox", err, ErrVolumeInUse)
	wantNoEntries(t, filepath.Join(f.DataDir, "sb2"))
	wantErr(t, "delete", f.DeleteVolume("vol1"), ErrVolumeInUse)
	wantErr(t, "grow", f.GrowVolume("vol1", 128), ErrVolumeInUse)

	// Its memory is not copied: that goes on with a state of the volume.
	snaps, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Snapshot(t.Context(), "sb1", snaps, "a/")
	wantErr(t, "snapshot", err, ErrHasVolume)
	_, err = f.Hibernate(t.Context(), "sb1", snaps, "a/")
	wantErr(t, "hibernate", err, ErrHasVolume)
	_, err = f.Save(t.Context(), "sb1", snaps, "a/", SaveOptions{})
	wantErr(t, "save", err, ErrHasVolume)
	_, err = f.Fork(t.Context(), "sb1", Spec{ID: "sb3"}, func() {})
	wantErr(t, "fork", err, ErrHasVolume)
	ctl.takeCalls()
	m, err := f.Save(t.Context(), "sb1", snaps, "b/", SaveOptions{RootOnly: true})
	if err != nil || len(m.Parts) != 1 {
		t.Fatalf("root only: %+v, %v", m, err)
	}

	if err := os.WriteFile(filepath.Join(f.DataDir, "sb1", "volume0.ext4"), []byte("written by the guest"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "written by the guest" || links(t, p) != 1 {
		t.Fatalf("after the sandbox: %q, %v", b, err)
	}
	// A sandbox from the files of a snapshot can have it.
	if _, err := f.Restore(t.Context(), siteVolume("sb4"), snaps, m); err != nil {
		t.Fatal(err)
	}
	if links(t, p) != 2 {
		t.Fatal("it doesn't have the volume")
	}
	if err := f.Destroy(t.Context(), "sb4"); err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteVolume("vol1"); err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteVolume("vol1"); err != nil { // again: it is gone
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("still there")
	}
}

// The new VM of a rebuild has the volume beside the old one; a stranger that says
// so has not.
func TestVolumeGoesToTheNextVM(t *testing.T) {
	needMkfs(t)
	f, _ := fakeFirecracker(t)
	for _, id := range []string{"vol1", "vol2"} {
		if err := f.CreateVolume(t.Context(), id, 64); err != nil {
			t.Fatal(err)
		}
	}
	other := siteVolume("sbother")
	other.Volumes[0].ID = "vol2"
	for _, s := range []Spec{siteVolume("sb1"), other} {
		if _, err := f.Create(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	next := siteVolume("sb1-b")
	for _, from := range []string{"sbother", "nobody"} {
		next.VolumesFrom = from
		_, err := f.Create(t.Context(), next)
		wantErr(t, "from "+from, err, ErrVolumeInUse)
	}
	next.VolumesFrom = "sb1"
	if _, err := f.Create(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.DataDir, ".volumes", "vol1.ext4")
	if links(t, p) != 3 {
		t.Fatalf("%d links", links(t, p))
	}
	third := siteVolume("sb1-c")
	third.VolumesFrom = "sb1"
	_, err := f.Create(t.Context(), third)
	wantErr(t, "a third VM", err, ErrVolumeInUse)
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "the new one has it", f.DeleteVolume("vol1"), ErrVolumeInUse)
	if b, _ := json.Marshal(next); strings.Contains(string(b), "VolumesFrom") {
		t.Fatalf("a record would say where the volumes came from: %s", b)
	}
}

// A VM that a previous node left has its volume until it is gone, and what that
// node didn't finish is removed.
func TestVolumeOutlivesItsNode(t *testing.T) {
	needMkfs(t)
	f, ctl, procs := jailedFake(t)
	if err := f.CreateVolume(t.Context(), "vol1", 64); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.CgroupRoot, "firecracker", "sb1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), siteVolume("sb1")); err != nil {
		t.Fatal(err)
	}
	for _, c := range ctl.takeCalls() {
		if c.Path == "/drives/volume0" && !strings.Contains(c.Body, `"path_on_host":"/volume0.ext4"`) {
			t.Errorf("in the jail: %s", c.Body)
		}
	}
	f.Release("sb1")
	half := filepath.Join(f.DataDir, ".volumes", "new-1.tmp")
	if err := os.WriteFile(half, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := nextLife(t, f, procs)
	if err := g.sweepVolumes(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(half); !errors.Is(err, os.ErrNotExist) {
		t.Error("a volume that was not finished is still there")
	}
	wantErr(t, "before the sweep", g.DeleteVolume("vol1"), ErrVolumeInUse)
	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	if links(t, filepath.Join(g.DataDir, ".volumes", "vol1.ext4")) != 1 {
		t.Error("something still has it")
	}
	if err := g.GrowVolume("vol1", 65); err != nil {
		t.Fatal(err)
	}
}

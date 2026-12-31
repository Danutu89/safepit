package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

const (
	forkVersion     = "Firecracker v1.19.0-safepit1"
	officialVersion = "Firecracker v1.19.0"
)

// noFill stands for the node that fills the memory of a fork. A test that runs as root
// where the kernel has userfaultfd would else try that with a VMM that has no memory.
func noFill(context.Context, *net.UnixListener, *os.File, int) error { return nil }

func TestIsSafepitFork(t *testing.T) {
	for v, want := range map[string]bool{
		forkVersion: true, "Firecracker v1.20.1-safepit12": true, officialVersion: false, "Firecracker v1.19.0-dev": false, "": false,
	} {
		if got := isSafepitFork(v); got != want {
			t.Errorf("%q: %t", v, got)
		}
	}
	if !versionAtLeast(forkVersion, 1, 19) || versionAtLeast(forkVersion, 1, 20) {
		t.Error("the version of our build is not read as 1.19")
	}
}

// The official Firecracker refuses a field that it does not know, and a drive that
// changes makes every template snapshot anew: it gets the very same bytes as before.
func TestRootDriveOfEachBuild(t *testing.T) {
	const start = `{"drive_id":"rootfs","path_on_host":"rootfs.ext4","is_root_device":true,"is_read_only":false`
	for name, c := range map[string]struct {
		version          string
		direct, syncOnly bool
		want             string
	}{
		"official":             {officialVersion, false, false, `,"io_engine":"Sync","discard":true}`},
		"official, asked more": {officialVersion, true, false, `,"io_engine":"Sync","discard":true}`},
		"old":                  {"Firecracker v1.16.1", true, false, `}`},
		"ours":                 {forkVersion, false, false, `,"io_engine":"Async","discard":true,"write_zeroes":true,"num_queues":1}`},
		"ours, no io_uring":    {forkVersion, false, true, `,"io_engine":"Sync","discard":true,"write_zeroes":true,"num_queues":1}`},
		"ours, direct I/O":     {forkVersion, true, false, `,"io_engine":"Async","discard":true,"write_zeroes":true,"direct_io":true,"blk_size":4096,"num_queues":1}`},
	} {
		f, ctl := fakeFirecracker(t)
		f.FirecrackerVersion, f.DirectIO, f.syncDisks = c.version, c.direct, c.syncOnly
		if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
			t.Fatal(err)
		}
		for _, call := range ctl.takeCalls() {
			if call.Path == "/drives/rootfs" && call.Body != start+c.want {
				t.Errorf("%s: %s", name, call.Body)
			}
		}
	}
}

// What a template snapshot was made with is in its name.
func TestTemplateSnapshotKeyHasWhatOurBuildAdds(t *testing.T) {
	f, _ := fakeFirecracker(t)
	f.Binary = f.KernelPath
	keys := map[string]string{}
	for name, set := range map[string]func(){
		"official":  func() { f.FirecrackerVersion = officialVersion },
		"ours":      func() {},
		"sync":      func() { f.syncDisks = true },
		"direct":    func() { f.DirectIO = true },
		"volumes":   func() { f.VolumeSlots = 1 },
		"volumes 2": func() { f.VolumeSlots = 2 },
	} {
		f.FirecrackerVersion, f.syncDisks, f.DirectIO, f.VolumeSlots = forkVersion, false, false, 0
		set()
		key, err := f.warmKey(Spec{})
		if err != nil {
			t.Fatal(err)
		}
		if other, dup := keys[key]; dup {
			t.Errorf("%s and %s have the same snapshot", name, other)
		}
		keys[key] = name
	}
}

// Only our build is started with room for all of its vsock connections.
func TestJailerFileLimit(t *testing.T) {
	for version, want := range map[string]bool{officialVersion: false, forkVersion: true} {
		f, ctl, _ := jailedFake(t)
		f.FirecrackerVersion = version
		if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
			t.Fatal(err)
		}
		args := ctl.vmmsCopy()[0].args
		at, end := slices.Index(args, "--resource-limit"), slices.Index(args, "--")
		if got := at >= 0 && at < end && args[at+1] == "no-file=17409"; got != want {
			t.Errorf("%s: %v", version, args)
		}
	}
}

// createRequests are the snapshots that the VMMs were asked for.
func createRequests(t *testing.T, ctl *fakeVMMCtl) (out []fcSnapshotCreate) {
	t.Helper()
	for _, c := range ctl.takeCalls() {
		if c.Path == "/snapshot/create" {
			var r fcSnapshotCreate
			if err := json.Unmarshal([]byte(c.Body), &r); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
	}
	return out
}

// The connections of a sandbox outlive its snapshots and its forks, where the VMM
// can do that. What hibernates has no use for them, and its snapshot is one that
// every Firecracker continues.
func TestSnapshotsKeepTheConnections(t *testing.T) {
	far := func(t *testing.T) snapshot.SnapshotStore { return distant{diskStore(t), nil} }
	for name, do := range map[string]struct {
		keeps bool
		run   func(t *testing.T, f *Firecracker) error
	}{
		"snapshot": {true, func(t *testing.T, f *Firecracker) error {
			_, err := f.Snapshot(t.Context(), "sb", diskStore(t), "s/")
			return err
		}},
		"save": {true, func(t *testing.T, f *Firecracker) error {
			_, err := f.Save(t.Context(), "sb", far(t), "s/", SaveOptions{})
			return err
		}},
		"fork": {true, func(t *testing.T, f *Firecracker) error {
			_, err := f.Fork(t.Context(), "sb", Spec{ID: "copy", DiskMiB: 1}, func() {})
			return err
		}},
		"hibernate": {false, func(t *testing.T, f *Firecracker) error {
			_, err := f.Hibernate(t.Context(), "sb", hibernationStore(t, f), "s/")
			return err
		}},
		"hibernate elsewhere": {false, func(t *testing.T, f *Firecracker) error {
			_, err := f.Hibernate(t.Context(), "sb", far(t), "s/")
			return err
		}},
	} {
		for _, c := range []struct{ node, vmm string }{
			{officialVersion, ""}, {forkVersion, ""},
			{forkVersion, officialVersion}, // adopted from before an upgrade
		} {
			t.Run(name+" "+c.node+" "+c.vmm, func(t *testing.T) {
				f, ctl := fakeFirecracker(t)
				f.FirecrackerVersion = c.node
				f.fillMemory = noFill
				if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
					t.Fatal(err)
				}
				in, err := f.get("sb")
				if err != nil {
					t.Fatal(err)
				}
				in.vmmVersion = c.vmm
				ctl.takeCalls()
				if err := do.run(t, f); err != nil {
					t.Fatal(err)
				}
				asked := createRequests(t, ctl)
				if len(asked) == 0 {
					t.Fatal("no snapshot")
				}
				want := do.keeps && isSafepitFork(in.version(f))
				for _, r := range asked {
					if r.KeepVsock != want {
						t.Errorf("%+v, want its connections kept: %t", r, want)
					}
				}
			})
		}
	}
}

// The official Firecracker would load some of our snapshots, and leave their guests
// with connections that lead nowhere.
func TestSnapshotOfOurBuildNeedsIt(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	f.FirecrackerVersion = forkVersion
	store := diskStore(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "sb", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	f.FirecrackerVersion = officialVersion
	ctl.takeCalls()
	_, err = f.Restore(t.Context(), Spec{ID: "copy", DiskMiB: 1}, store, m)
	if err == nil || !strings.Contains(err.Error(), forkVersion) || !strings.Contains(err.Error(), "runs "+officialVersion) {
		t.Fatalf("got %v", err)
	}
	if calls := ctl.takeCalls(); len(calls) != 0 {
		t.Errorf("a VMM was asked: %+v", calls)
	}
	if _, err := os.Stat(f.layout("copy").sandboxDir); err == nil {
		t.Error("its directory is left")
	}
	// The other way round is fine.
	f.FirecrackerVersion, m.FirecrackerVersion = forkVersion, officialVersion
	if _, err := f.Restore(t.Context(), Spec{ID: "copy", DiskMiB: 1}, store, m); err != nil {
		t.Fatal(err)
	}
}

// ---- Volumes ----

func volumeVM(t *testing.T) (*Firecracker, *fakeVMMCtl, string) {
	t.Helper()
	f, ctl := fakeFirecracker(t)
	f.fillMemory = noFill
	f.FirecrackerVersion, f.VolumeSlots = forkVersion, 2
	if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(filepath.Dir(f.DataDir), "data.img")
	if err := os.WriteFile(image, []byte("DATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, ctl, image
}

func TestVolumesComeAndGo(t *testing.T) {
	f, ctl, image := volumeVM(t)
	l := f.layout("sb")
	var slots []string
	started := false
	for _, c := range ctl.takeCalls() {
		if strings.HasPrefix(c.Path, "/drives/volume") {
			if started {
				t.Error("a place for a volume after the start of the VM")
			}
			slots = append(slots, c.Path+" "+c.Body)
		}
		started = started || c.Path == "/actions"
	}
	if len(slots) != 2 || !strings.Contains(slots[0], `"path_on_host":"empty.img","is_root_device":false,"is_read_only":false`) {
		t.Fatalf("places: %v", slots)
	}
	if st, err := os.Stat(l.hostPath(emptyImage)); err != nil || st.Size() != 0 {
		t.Fatalf("the empty file: %v, %v", st, err)
	}

	patches := func() (out []string) {
		for _, c := range ctl.takeCalls() {
			if c.Method == "PATCH" && strings.HasPrefix(c.Path, "/drives/") {
				out = append(out, c.Path+" "+c.Body)
			}
		}
		return out
	}
	for range 2 {
		if err := f.AttachDrive(t.Context(), "sb", "volume2", image); err != nil {
			t.Fatal(err)
		}
		if got := patches(); len(got) != 1 || got[0] != `/drives/volume2 {"drive_id":"volume2","path_on_host":"volume2.img"}` {
			t.Errorf("attached with %v", got)
		}
		sameFile(t, image, l.hostPath("volume2.img"))
		if err := f.AttachDrive(t.Context(), "sb", "volume2", image); !errors.Is(err, ErrNoSlot) {
			t.Errorf("a second volume in one place: %v", err)
		}
		// Two VMs on one file system would destroy it.
		if _, err := f.Fork(t.Context(), "sb", Spec{ID: "copy", DiskMiB: 1}, func() {}); !errors.Is(err, errInUse) {
			t.Errorf("a fork with a volume: %v", err)
		}
		if err := f.DetachDrive(t.Context(), "sb", "volume2"); err != nil {
			t.Fatal(err)
		}
		if got := patches(); len(got) != 1 || got[0] != `/drives/volume2 {"drive_id":"volume2","path_on_host":"empty.img"}` {
			t.Errorf("detached with %v", got)
		}
		if _, err := os.Lstat(l.hostPath("volume2.img")); err == nil {
			t.Error("the volume is still in the directory of the VM")
		}
	}
	if err := f.DetachDrive(t.Context(), "sb", "volume2"); !errors.Is(err, ErrNotFound) {
		t.Errorf("detached twice: %v", err)
	}
	// The copy has places too, which its VMM opens as it loads.
	if _, err := f.Fork(t.Context(), "sb", Spec{ID: "copy", DiskMiB: 1}, func() {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.layout("copy").hostPath(emptyImage)); err != nil {
		t.Error(err)
	}
	if readFile(t, image) != "DATA" {
		t.Error("the volume changed")
	}
}

// What fails leaves the place as it was.
func TestVolumesThatFail(t *testing.T) {
	f, ctl, image := volumeVM(t)
	link := image + ".link"
	if err := os.Symlink(image, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ drive, image string }{
		{"volume3", image}, {"volume0", image}, {"volume01", image}, {"rootfs", image}, {"volume1", image + ".none"}, {"volume1", link}, {"volume1", filepath.Dir(image)},
	} {
		if err := f.AttachDrive(t.Context(), "sb", c.drive, c.image); err == nil {
			t.Errorf("%s took %s", c.drive, c.image)
		}
	}
	ctl.refuse = func(path string) bool { return path == "/drives/volume1" }
	if err := f.AttachDrive(t.Context(), "sb", "volume1", image); err == nil {
		t.Error("attached, though the VMM refused")
	}
	if _, err := os.Lstat(f.layout("sb").hostPath("volume1.img")); err == nil {
		t.Error("a volume that was refused is in the directory of the VM")
	}
	ctl.refuse = nil
	if err := f.AttachDrive(t.Context(), "sb", "volume1", image); err != nil {
		t.Fatal(err)
	}
	ctl.refuse = func(path string) bool { return path == "/drives/volume1" }
	if err := f.DetachDrive(t.Context(), "sb", "volume1"); err == nil {
		t.Error("detached, though the VMM refused")
	}
	ctl.refuse = nil
	if err := f.DetachDrive(t.Context(), "sb", "volume1"); err != nil {
		t.Errorf("the second try: %v", err)
	}
}

// The official Firecracker has no such places, whatever is asked.
func TestNoVolumesOnTheOfficialFirecracker(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	f.FirecrackerVersion, f.VolumeSlots = officialVersion, 2
	if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	for _, c := range ctl.takeCalls() {
		if strings.HasPrefix(c.Path, "/drives/volume") {
			t.Errorf("asked for %s", c.Path)
		}
	}
	if err := f.AttachDrive(context.Background(), "sb", "volume1", f.KernelPath); !errors.Is(err, ErrNoSlot) {
		t.Errorf("got %v", err)
	}
}

package runtime

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// toolchainFake is a runtime whose template has a toolchain.img.
func toolchainFake(t *testing.T) (f *Firecracker, ctl *fakeVMMCtl, image string) {
	t.Helper()
	f, ctl = fakeFirecracker(t)
	f.FirecrackerVersion = "Firecracker v1.19.0"
	// As root on Linux the node fills the memory of a VM, which the fake one can't take.
	f.fillMemory = func(context.Context, *net.UnixListener, *os.File, int) error { return nil }
	image = filepath.Join(f.TemplatesDir, "base", toolchainFile)
	writeToolchain(t, image, "TOOLS")
	return f, ctl, image
}

// writeToolchain puts another file in the place of the one that is there.
func writeToolchain(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestToolchainIsSharedReadOnly(t *testing.T) {
	f, ctl, image := toolchainFake(t)
	for _, id := range []string{"sb1", "sb2"} {
		if _, err := f.Create(t.Context(), Spec{ID: id, DiskMiB: 1}); err != nil {
			t.Fatal(err)
		}
		sameFile(t, image, f.layout(id).hostPath(toolchainFile))
	}
	if st, _ := os.Stat(image); st.Mode().Perm() != 0o444 {
		t.Fatalf("its mode is %v", st.Mode())
	}
	var found int
	for _, c := range ctl.takeCalls() {
		if c.Path == "/pmem/toolchain" {
			found++
			assertJSON(t, c.Body, `{"id":"toolchain","path_on_host":"toolchain.img","root_device":false,"read_only":true}`)
		}
	}
	if found != 2 {
		t.Fatalf("%d devices", found)
	}
	// A sandbox that goes leaves the file to the others.
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(image); err != nil || string(b) != "TOOLS" {
		t.Fatalf("%q, %v", b, err)
	}

	// One with a system of its own has nothing of the template.
	if _, err := f.Create(t.Context(), Spec{ID: "sb3", DiskMiB: 1, NoTemplate: true}); err != nil {
		t.Fatal(err)
	}
	f.FirecrackerVersion = "Firecracker v1.16.0"
	if _, err := f.Create(t.Context(), Spec{ID: "sb4", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if n := called(ctl.takeCalls(), "/pmem/toolchain"); n != 0 {
		t.Fatalf("%d devices, want none", n)
	}
}

func TestToolchainThatIsNoFile(t *testing.T) {
	f, _, image := toolchainFake(t)
	for name, breaks := range map[string]func() error{
		"empty":     func() error { return os.WriteFile(image, nil, 0o644) },
		"directory": func() error { return os.Mkdir(image, 0o755) },
		"dangling":  func() error { return os.Symlink("nowhere", image) },
	} {
		if err := os.RemoveAll(image); err != nil {
			t.Fatal(err)
		}
		if err := breaks(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err == nil || !strings.Contains(err.Error(), toolchainFile) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSnapshotNeedsItsToolchain(t *testing.T) {
	f, _, image := toolchainFake(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "sb1", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.Save(t.Context(), "sb1", store, "v/", SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	vmm, sum := cutToolchain(m.FirecrackerVersion)
	if vmm != "Firecracker v1.19.0" || len(sum) < 32 || saved.FirecrackerVersion != m.FirecrackerVersion {
		t.Fatalf("the snapshots name %q and %q", m.FirecrackerVersion, saved.FirecrackerVersion)
	}
	restore := func(m *snapshot.Manifest) error {
		if _, err := f.Restore(t.Context(), Spec{ID: "sb2", DiskMiB: 1}, store, m); err != nil {
			return err
		}
		sameFile(t, image, f.layout("sb2").hostPath(toolchainFile))
		return f.Destroy(t.Context(), "sb2")
	}
	for _, m := range []*snapshot.Manifest{m, saved} {
		if err := restore(m); err != nil {
			t.Fatal(err)
		}
	}
	// The same bytes in another file, as on another node.
	writeToolchain(t, image, "TOOLS")
	if err := restore(m); err != nil {
		t.Fatal(err)
	}
	writeToolchain(t, image, "OTHER")
	if err := restore(m); err == nil || !strings.Contains(err.Error(), sum) {
		t.Fatalf("restored on other files: %v", err)
	}
	// A fork runs on what its source has, not on what the template has now.
	if _, err := f.Fork(t.Context(), "sb1", Spec{ID: "sb3", DiskMiB: 1}, func() {}); err != nil {
		t.Fatal(err)
	}
	sameFile(t, f.layout("sb1").hostPath(toolchainFile), f.layout("sb3").hostPath(toolchainFile))
	again, err := f.Snapshot(t.Context(), "sb3", store, "f/")
	if err != nil || again.FirecrackerVersion != m.FirecrackerVersion {
		t.Fatalf("the fork's snapshot names %+v, %v", again, err)
	}
	if err := os.Remove(image); err != nil {
		t.Fatal(err)
	}
	if err := restore(m); err == nil || !strings.Contains(err.Error(), "has none on this node") {
		t.Fatalf("restored without: %v", err)
	}
	if f.isKnown("sb2") {
		t.Fatal("something of sb2 is left")
	}
}

func TestToolchainAndMoves(t *testing.T) {
	f, _, image := toolchainFake(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	from, err := f.MoveHost(t.Context(), "sb1", Spec{})
	if err != nil || from.Image == "" {
		t.Fatalf("%+v, %v", from, err)
	}
	has, err := f.MoveHost(t.Context(), "", Spec{})
	if err != nil {
		t.Fatal(err)
	}
	slept := MoveHost{Version: from.Version + toolchainMark + from.Image} // from a manifest
	for _, h := range []MoveHost{from, slept} {
		if why := f.FitsMove(has, h); why != "" {
			t.Errorf("%+v: %s", h, why)
		}
	}
	writeToolchain(t, image, "OTHER")
	if has, err = f.MoveHost(t.Context(), "", Spec{}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []MoveHost{from, slept} {
		if why := f.FitsMove(has, h); !strings.Contains(why, toolchainFile) {
			t.Errorf("%+v: %q", h, why)
		}
	}
	// A sandbox without one can go where there is one.
	if why := f.FitsMove(has, MoveHost{Version: from.Version}); why != "" {
		t.Error(why)
	}
}

func TestTemplateSnapshotIsOfItsToolchain(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	f.FirecrackerVersion = "Firecracker v1.19.0"
	image := filepath.Join(f.TemplatesDir, "base", toolchainFile)
	f.Binary = f.KernelPath // a file that is there
	plain, err := f.warmKey(Spec{})
	if err != nil {
		t.Fatal(err)
	}
	writeToolchain(t, image, "TOOLS")
	openWarm(t, f)
	key := waitWarm(t, f)
	if len(key) != 1 || key[0] == plain {
		t.Fatalf("snapshots %v; without the file it is %s", key, plain)
	}
	ctl.takeCalls()
	if _, err := f.Create(t.Context(), Spec{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if calls := ctl.takeCalls(); called(calls, "/snapshot/load") != 1 || called(calls, "/pmem/toolchain") != 0 {
		t.Fatalf("it was not restored: %+v", calls)
	}
	sameFile(t, image, f.layout("sb1").hostPath(toolchainFile))
	time.Sleep(2 * time.Millisecond) // another time, also where the inode is used again
	writeToolchain(t, image, "OTHER")
	if err := f.sameToolchain(f.layout("sb1"), Spec{}, key[0]); err == nil {
		t.Fatal("the old snapshot would run on the new file")
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb2"}); err != nil {
		t.Fatal(err)
	}
	if calls := ctl.takeCalls(); called(calls, "/snapshot/load") != 0 {
		t.Fatal("the old snapshot was restored")
	}
}

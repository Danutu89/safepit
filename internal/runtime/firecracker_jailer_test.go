package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// fakeJail puts a jailer in PATH and returns a runtime that would use it.
// Every file is given to the user running the test, the only one it may.
func fakeJail(t *testing.T) (*Firecracker, *fakeVMMCtl) {
	t.Helper()
	f, ctl := fakeFirecracker(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "jailer"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return f, ctl
}

func TestFirecrackerUsesInstalledJailer(t *testing.T) {
	cg := t.TempDir()
	controllers := func(s string) {
		if err := os.WriteFile(filepath.Join(cg, "cgroup.controllers"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	controllers("cpuset cpu io memory pids\n")
	mounts := "proc /proc proc rw 0 0\ncgroup2 " + cg + " cgroup2 rw,nosuid 0 0\n"
	f, _ := fakeJail(t)
	if err := f.useJailer(0, mounts); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(f.Jailer) != "jailer" || f.CgroupRoot != cg || f.JailerUID <= 0 || f.JailerGID <= 0 {
		t.Fatalf("jailer %q, cgroups %q, uid %d, gid %d", f.Jailer, f.CgroupRoot, f.JailerUID, f.JailerGID)
	}
	if dir := f.layout("sb1").dir; !strings.HasPrefix(dir, f.DataDir+"/") {
		t.Fatalf("jail in %s, want it under the data dir", dir)
	}

	refused := func(name, want string, euid int, mounts string) {
		t.Helper()
		f, _ := fakeFirecracker(t)
		err := f.useJailer(euid, mounts)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "--no-jailer") {
			t.Errorf("%s: err %v, want %q and the way out", name, err, want)
		}
		if f.Jailer != "" {
			t.Errorf("%s: jailer %q", name, f.Jailer)
		}
	}
	refused("not root", "root", 1000, mounts)
	refused("no cgroup v2", "cgroup v2", 0, "proc /proc proc rw 0 0\n")
	refused("read-only cgroups", "cgroup v2", 0, strings.Replace(mounts, "rw,nosuid", "ro,nosuid", 1))
	controllers("cpuset cpu\n")
	refused("no memory controller", "memory controller", 0, mounts)
	t.Setenv("PATH", t.TempDir())
	refused("not installed", "not in PATH", 0, mounts)
}

// Without the jailer a guest that breaks out of its VMM is root on the server:
// the node must not start like that, nor quietly run something else, unless
// the operator says so.
func TestOpenRefusesFirecrackerWithoutJailer(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "runsc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	usable := machine{goos: "linux", newFirecracker: func(vms string) (*Firecracker, error) {
		return &Firecracker{Binary: "/usr/bin/firecracker", DataDir: vms}, nil
	}}
	for _, pref := range []string{"firecracker", "auto"} {
		rt, err := open(pref, t.TempDir(), Options{}, usable)
		if err == nil {
			rt.Close()
			t.Errorf("%s: opened %s without the jailer", pref, rt.Name())
		} else if !strings.Contains(err.Error(), "jailer is not in PATH") || !strings.Contains(err.Error(), "--no-jailer") {
			t.Errorf("%s: %v", pref, err)
		}
		rt, err = open(pref, t.TempDir(), Options{NoJailer: true}, usable)
		if err != nil {
			t.Errorf("%s with NoJailer: %v", pref, err)
			continue
		}
		if f, ok := rt.(*Firecracker); !ok || f.Jailer != "" {
			t.Errorf("%s with NoJailer: opened %s", pref, rt.Name())
		}
		rt.Close()
	}
}

// Two VMMs with the same user could signal and trace each other.
func TestFirecrackerJailedVMMsHaveTheirOwnUser(t *testing.T) {
	f := &Firecracker{Binary: "/usr/bin/firecracker", Jailer: "/usr/bin/jailer", JailerUID: 5000, JailerGID: 6000}
	seen := map[string]bool{}
	for _, id := range []string{"sb1", "sb2"} {
		if err := f.reserve(id); err != nil {
			t.Fatal(err)
		}
		_, _, args := f.vmmCommand(f.layout(id), Spec{ID: id})
		for _, flag := range []string{"--uid", "--gid"} {
			v := args[slices.Index(args, flag)+1]
			if seen[flag+v] {
				t.Fatalf("%s: %s %s is already used", id, flag, v)
			}
			seen[flag+v] = true
		}
	}
}

func TestFirecrackerJailedLifecycle(t *testing.T) {
	f, _ := fakeFirecracker(t)
	f.Jailer = "/usr/bin/jailer"
	f.JailerUID, f.JailerGID = os.Getuid(), os.Getgid()
	f.JailerChrootBase = f.DataDir
	f.CgroupRoot = t.TempDir()
	cgroup := filepath.Join(f.CgroupRoot, "firecracker", "a")
	if err := os.MkdirAll(cgroup, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := f.EgressListen("a")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := f.Create(t.Context(), Spec{ID: "a", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "a", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cgroup); !os.IsNotExist(err) {
		t.Errorf("the cgroup of the VMM is left: %v", err)
	}
	if _, err := f.Restore(t.Context(), Spec{ID: "b", DiskMiB: 1}, store, m); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
}

// A VMM that was broken into owns its jail and may replace what the node
// opens there.
func TestFirecrackerDoesNotFollowLinksInTheJail(t *testing.T) {
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "a", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "b", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	replace := func(name, target string) {
		t.Helper()
		p := f.layout("a").hostPath(name)
		os.Remove(p)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	replace("v.sock", f.layout("b").hostPath("v.sock"))
	if c, err := f.Dial(t.Context(), "a", 10000); err == nil {
		c.Close()
		t.Error("Dial reached the guest of another sandbox through a symlink")
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("HOST"), 0o600); err != nil {
		t.Fatal(err)
	}
	replace("rootfs.ext4", secret)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Snapshot(t.Context(), "a", store, "s/"); err == nil {
		t.Error("Snapshot uploaded a host file through a symlink")
	}
}

// Each version of Firecracker is in a directory of its own, and /usr/local/bin
// has links to the current one. A node takes the jailer beside the VMM it
// resolved when it started: an upgrade that moves the links meanwhile must not
// give it the jailer of another version.
func TestFirecrackerTakesTheJailerOfItsVersion(t *testing.T) {
	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mounts := "cgroup2 " + cg + " cgroup2 rw 0 0\n"
	lib, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, v := range []string{"v1", "v2"} {
		for _, b := range []string{"firecracker", "jailer"} {
			p := filepath.Join(lib, "firecracker-"+v, b)
			os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	link := func(v string) {
		t.Helper()
		for _, b := range []string{"firecracker", "jailer"} {
			os.Remove(filepath.Join(bin, b))
			if err := os.Symlink(filepath.Join(lib, "firecracker-"+v, b), filepath.Join(bin, b)); err != nil {
				t.Fatal(err)
			}
		}
	}
	link("v1")
	t.Setenv("PATH", bin)
	f, _ := fakeFirecracker(t)
	f.Binary = filepath.Join(lib, "firecracker-v1", "firecracker")
	link("v2")
	if err := f.useJailer(0, mounts); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(lib, "firecracker-v1", "jailer"); f.Jailer != want {
		t.Errorf("jailer %s, want %s", f.Jailer, want)
	}

	// A VMM without a jailer beside it takes the one in PATH, by its real path.
	f, _ = fakeFirecracker(t)
	f.Binary = filepath.Join(t.TempDir(), "firecracker")
	if err := f.useJailer(0, mounts); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(lib, "firecracker-v2", "jailer"); f.Jailer != want {
		t.Errorf("jailer %s, want %s", f.Jailer, want)
	}
}

// runsc is taken by its real path too: its gvisor-bin directory is beside the
// file, and an upgrade moves the link in PATH to another version.
func TestRuntimeBinariesByTheirRealPath(t *testing.T) {
	lib, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	real := filepath.Join(lib, "gvisor-20261221", "runsc")
	os.MkdirAll(filepath.Dir(real), 0o755)
	os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755)
	if err := os.Symlink(real, filepath.Join(bin, "runsc")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if got, err := resolveBinary("runsc"); err != nil || got != real {
		t.Errorf("runsc: %q, %v; want %s", got, err, real)
	}
	if _, err := resolveBinary("firecracker"); err == nil {
		t.Error("a binary that is not in PATH was found")
	}
}

// The jailer copies its exec file into each jail. From the data volume, where
// the jails are, that copy is a clone on a file system with reflinks; from where
// firecracker is installed it writes all of the binary for every VM that starts,
// behind whatever else the host has to write. On a busy disk that took longer
// than the VMM has to open its API socket, and a fork failed.
func TestJailerCopiesFirecrackerFromTheDataVolume(t *testing.T) {
	installed := filepath.Join(t.TempDir(), "firecracker")
	install := func(content string) {
		if err := os.WriteFile(installed, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	install("vmm 1")
	data := t.TempDir()
	open := func() (*Firecracker, string) {
		t.Helper()
		f := &Firecracker{Binary: installed, Jailer: "/usr/bin/jailer", DataDir: data, JailerChrootBase: data}
		f.stageExec()
		_, _, args := f.vmmCommand(f.layout("sb1"), Spec{ID: "sb1"})
		return f, args[slices.Index(args, "--exec-file")+1]
	}
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	f, exec := open()
	if !strings.HasPrefix(exec, data+string(filepath.Separator)) || filepath.Base(exec) != "firecracker" {
		t.Fatalf("--exec-file %s: want a file named firecracker under %s", exec, data)
	}
	if read(exec) != "vmm 1" {
		t.Fatalf("the copy has %q", read(exec))
	}
	if st, err := os.Stat(exec); err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("the copy: %v %v", st, err)
	}
	if got := filepath.Base(f.cgroup("sb1")); got != "sb1" || filepath.Base(filepath.Dir(f.cgroup("sb1"))) != "firecracker" {
		t.Fatalf("cgroup %s: its name comes from the installed binary", f.cgroup("sb1"))
	}
	if names, _ := leftovers(data); len(names) != 0 {
		t.Fatalf("the copy is taken for a leftover: %v", names)
	}

	// The next process uses the same copy; one that is damaged is made again.
	if _, again := open(); again != exec {
		t.Fatalf("next process: %s, want %s", again, exec)
	}
	if err := os.WriteFile(exec, []byte("vmm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, again := open(); again != exec || read(again) != "vmm 1" {
		t.Fatalf("a damaged copy: %s has %q", again, read(again))
	}

	// Another version has a copy of its own, and the one before goes.
	install("vmm 2")
	_, next := open()
	if next == exec || read(next) != "vmm 2" {
		t.Fatalf("another version: %s has %q", next, read(next))
	}
	if _, err := os.Stat(exec); !os.IsNotExist(err) {
		t.Fatalf("the copy of the version before is still there: %v", err)
	}

	// Without a place for it, the jailer copies from where it is installed.
	f = &Firecracker{Binary: installed, Jailer: "/usr/bin/jailer", DataDir: filepath.Join(installed, "not-a-dir")}
	f.stageExec()
	if _, _, args := f.vmmCommand(f.layout("sb1"), Spec{ID: "sb1"}); args[slices.Index(args, "--exec-file")+1] != installed {
		t.Fatalf("no data volume: %q", args)
	}
}

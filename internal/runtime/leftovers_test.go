package runtime

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLockDirRefusesASecondNode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vms")
	first, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockDir(dir); err == nil || !strings.Contains(err.Error(), "--data-dir") {
		t.Fatalf("second node on the same directory: %v", err)
	}
	first.Close()
	again, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}

// sleeper starts a process that only a kill ends, as a VMM of a dead node.
func sleeper(t *testing.T, dir string) (pid int, gone chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	gone = make(chan struct{})
	go func() { cmd.Wait(); close(gone) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-gone })
	return cmd.Process.Pid, gone
}

func waitGone(t *testing.T, gone chan struct{}) {
	t.Helper()
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Error("a VMM of the previous node still runs")
	}
}

// hibernatedIn puts in a node's data directory what a hibernated sandbox needs
// to be resumed. The returned function checks that it is all still there.
func hibernatedIn(t *testing.T, data, id string) (files []string, check func()) {
	t.Helper()
	for _, name := range []string{
		"hibernate-key", "hibernated/" + id + ".rec", "templates/base/rootfs.ext4",
		"snapshots/sandboxes/" + id + "/hibernate/manifest.json",
		"snapshots/sandboxes/" + id + "/hibernate/mem.bin",
	} {
		path := filepath.Join(data, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, path)
	}
	return files, func() {
		t.Helper()
		for _, path := range files {
			if b, err := os.ReadFile(path); err != nil || !strings.HasSuffix(filepath.ToSlash(path), string(b)) {
				t.Errorf("a hibernated sandbox needs %s: %q %v", path, b, err)
			}
		}
	}
}

func TestFirecrackerSweepClearsThePreviousNode(t *testing.T) {
	data := t.TempDir()
	files, checkHibernated := hibernatedIn(t, data, "sbjailed")
	f := &Firecracker{DataDir: filepath.Join(data, "vms"), CgroupRoot: filepath.Join(data, "cg")}
	plain := filepath.Join(f.DataDir, "sbplain")
	jail := filepath.Join(f.DataDir, "firecracker-v1", "sbjailed", "root")
	for _, d := range []string{plain, jail} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "rootfs.ext4"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A jail has its files by hard link, a VM without one may by symlink.
	for i, path := range files {
		name := "snap" + strconv.Itoa(i)
		if err := errors.Join(os.Link(path, filepath.Join(jail, name)), os.Symlink(path, filepath.Join(plain, name)),
			os.Symlink(filepath.Dir(path), filepath.Join(jail, name+"-dir"))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.DataDir, lockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A /proc where the VMM's entry disappears with it.
	proc := filepath.Join(data, "proc")
	pid, gone := sleeper(t, plain)
	entry := filepath.Join(proc, strconv.Itoa(pid))
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(entry, "cwd")); err != nil {
		t.Fatal(err)
	}
	go func() { <-gone; os.RemoveAll(entry) }()

	if err := f.sweep(proc); err != nil {
		t.Fatal(err)
	}
	waitGone(t, gone)
	entries, err := os.ReadDir(f.DataDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != lockName {
		t.Fatalf("left in the data dir: %v %v", entries, err)
	}
	checkHibernated()
}

func TestGVisorSweepClearsThePreviousNode(t *testing.T) {
	runsc := &fakeRunsc{}
	data := t.TempDir()
	_, checkHibernated := hibernatedIn(t, data, "sbold")
	g := &GVisor{DataDir: filepath.Join(data, "containers"), Run: runsc.run, noMount: true}
	if err := os.MkdirAll(filepath.Join(g.DataDir, "sbold", "sock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	wantNoEntries(t, g.DataDir)
	checkHibernated()
	var deleted bool
	for _, args := range runsc.take() {
		line := strings.Join(args, " ")
		deleted = deleted || strings.Contains(line, "delete --force sbold")
	}
	if !deleted {
		t.Fatal("the container of the previous node was not deleted")
	}
}

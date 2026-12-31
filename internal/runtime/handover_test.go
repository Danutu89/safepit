package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// everyFile lists what is below the directories, with sizes.
func everyFile(t *testing.T, dirs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			size := info.Size()
			if d.IsDir() {
				size = 0
			}
			b.WriteString(p + " " + info.Mode().String() + " " + time.Duration(size).String() + "\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

func TestSuccessorWaitsWithWhatItDeletes(t *testing.T) {
	f, ctl, procs := jailedFake(t)
	k := startKept(t, f, ctl)
	vmm := ctl.vmmsCopy()[0]
	// What a node that died left: Open deletes it.
	for _, dir := range []string{"firecracker/gone", "other-vmm/sb7/root", "half"} {
		if err := os.MkdirAll(filepath.Join(f.DataDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Not a directory, so nobody's: every VM has a user of its own, and here
	// there is only one.
	if err := os.WriteFile(filepath.Join(f.DataDir, "firecracker/gone/root"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"firecracker/gone", "other-vmm/sb7"} {
		if err := os.MkdirAll(filepath.Join(f.CgroupRoot, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	before := everyFile(t, f.DataDir, f.CgroupRoot)

	g := &Firecracker{Binary: f.Binary, Jailer: f.Jailer, JailerUID: f.JailerUID, JailerGID: f.JailerGID,
		JailerChrootBase: f.JailerChrootBase, CgroupRoot: f.CgroupRoot, KernelPath: f.KernelPath,
		TemplatesDir: f.TemplatesDir, DataDir: f.DataDir, StartVMM: f.StartVMM, procs: procs, waits: true}
	if err := g.holdLeftovers(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if after := everyFile(t, f.DataDir, f.CgroupRoot); after != before {
		t.Fatalf("a runtime that is only open changed files:\n%s\nbefore:\n%s", after, before)
	}
	if _, err := g.Adopt(t.Context(), Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}, k); err != nil {
		t.Fatal(err)
	}
	f.Retire()
	if err := f.Close(); err != nil || vmm.isDead() {
		t.Fatalf("the VMM went with the process that handed over: %v", err)
	}
	if err := g.Own(); err != nil {
		t.Fatal(err)
	}
	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"firecracker/gone", "other-vmm", "half"} {
		if _, err := os.Stat(filepath.Join(f.DataDir, dir)); !os.IsNotExist(err) {
			t.Errorf("%s of a dead node is left: %v", dir, err)
		}
	}
	if vmm.isDead() {
		t.Fatal("the adopted VMM was swept")
	}
	guestAnswers(t, g, "sb1")
	if err := g.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
}

func TestTheLockGoesFromOneProcessToTheNext(t *testing.T) {
	dir := t.TempDir()
	lock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &Firecracker{lock: lock}
	handed, err := f.LockFile()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := takeLock(t.TempDir(), handed); err == nil {
		t.Error("the lock of another directory was taken")
	}
	got, err := takeLock(dir, handed)
	if err != nil {
		t.Fatal(err)
	}
	f.Retire()
	if other, err := lockDir(dir); err == nil {
		other.Close()
		t.Error("a third process got the lock")
	}
	got.Close()
	other, err := lockDir(dir)
	if err != nil {
		t.Fatalf("the lock is still held: %v", err)
	}
	other.Close()
}

func TestSettledRuntimeGoesOn(t *testing.T) {
	f, _ := readyFirecracker(t, 2, nil)
	f.Settle()
	f.mu.Lock()
	left := len(f.insts)
	f.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d VMs are left after it settled", left)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1"}); err != nil {
		t.Fatalf("a create that came before the end: %v", err)
	}
	f.Unsettle()
	waitReady(t, f, 2)
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
}

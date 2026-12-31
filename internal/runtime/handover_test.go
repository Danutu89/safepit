package runtime

import (
	"encoding/json"
	"errors"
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

// A new process adopts a container that runs, with what it writes, and one that
// is paused. What nobody adopts goes when it owns the directory.
func TestGVisorHandsOver(t *testing.T) {
	base := shortTempDir(t, "spgv-")
	if err := os.MkdirAll(filepath.Join(base, "templates", "base", "rootfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	runsc := &fakeRunsc{}
	runsc.onRun = func(args ...string) error { startFakeAgent(t, args); return nil }
	open := func(lock *os.File) *GVisor {
		g := &GVisor{DataDir: filepath.Join(base, "containers"), TemplatesDir: filepath.Join(base, "templates"), Run: runsc.run, noMount: true}
		if err := os.MkdirAll(g.DataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var err error
		if g.lock, err = takeLock(g.DataDir, lock); err != nil {
			t.Fatal(err)
		}
		g.waits = lock != nil
		return g
	}
	old := open(nil)
	for _, id := range []string{"runs", "stands", "lost"} {
		if _, err := old.Create(t.Context(), Spec{ID: id, MemoryMiB: 256}); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Pause(t.Context(), "stands"); err != nil {
		t.Fatal(err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pw.Close()
	in, _ := old.get("runs")
	in.readOutput(pr)
	if _, err := old.Keep("runs"); !errors.Is(err, ErrNotKept) {
		t.Fatalf("a container outlives a node that just stops: %v", err)
	}

	old.Settle()
	kept := map[string]*Kept{}
	for _, id := range []string{"runs", "stands"} {
		if err := old.Movable(id); err != nil {
			t.Fatal(err)
		}
		if kept[id], err = old.Keep(id); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(kept[id]) // as the record has it
		if err != nil {
			t.Fatal(err)
		}
		kept[id] = &Kept{}
		if err := json.Unmarshal(b, kept[id]); err != nil {
			t.Fatal(err)
		}
		if kept[id].Output, err = old.Output(id); err != nil || (kept[id].Output != nil) != (id == "runs") {
			t.Fatalf("output of %s: %v, %v", id, kept[id].Output, err)
		}
	}
	lock, err := old.LockFile()
	if err != nil {
		t.Fatal(err)
	}
	next := open(lock)
	defer next.Close()
	runsc.take()
	for id, want := range map[string]bool{"runs": false, "stands": true} {
		if paused, err := next.Adopt(t.Context(), Spec{ID: id, MemoryMiB: 256}, kept[id]); err != nil || paused != want {
			t.Fatalf("%s: paused %v, %v", id, paused, err)
		}
	}
	for _, args := range runsc.take() {
		if args[3] != "state" {
			t.Errorf("before it owns them: runsc %v", args)
		}
	}
	old.Retire()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(next.Own(), next.SweepLeftovers()); err != nil {
		t.Fatal(err)
	}
	if entries, err := filepath.Glob(filepath.Join(next.DataDir, "*")); err != nil || len(entries) != 3 { // with the lock
		t.Errorf("left: %v, %v", entries, err)
	}
	if _, err := pw.WriteString("after the handover\n"); err != nil {
		t.Fatal(err)
	}
	in, _ = next.get("runs")
	eventuallyTrue(t, func() bool { return strings.Contains(in.console.String(), "after the handover") })
	if in.output == nil || closed(in.output) {
		t.Error("the container counts as ended")
	}
	pw.Close()
	eventuallyTrue(t, func() bool { return closed(in.output) })
	if err := next.Resume(t.Context(), "stands"); err != nil {
		t.Fatal(err)
	}
	// Nobody can take them once their process is gone.
	third := open(lockOf(t, next))
	third.waits = false
	if _, err := third.Adopt(t.Context(), Spec{ID: "stands"}, kept["stands"]); err == nil {
		t.Error("adopted without a handover")
	}
	third.lock.Close()
}

func lockOf(t *testing.T, g *GVisor) *os.File {
	t.Helper()
	f, err := g.LockFile()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func eventuallyTrue(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it did not happen")
		}
	}
}

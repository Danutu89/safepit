package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// fakeProcs is /proc for the fake VMMs of fakeVMMCtl: each one is a process
// with its PID, started at its PID, running /firecracker as the sandbox's user
// in its cgroup.
type fakeProcs struct {
	mu   sync.Mutex
	ctl  *fakeVMMCtl
	f    *Firecracker
	boot string
	// change, when set, edits what is said about a process.
	change func(*procInfo)
	// peerOf, when set, says who listens on a socket.
	peerOf func(path string, pid int) int
	pipes  []*os.File
}

func (p *fakeProcs) vmm(pid int) (*fakeVMM, error) {
	for _, v := range p.ctl.vmmsCopy() {
		if v.pid() == pid && !v.isDead() {
			return v, nil
		}
	}
	return nil, os.ErrNotExist
}

func (p *fakeProcs) bootID() (string, error) { return p.boot, nil }

func (p *fakeProcs) inspect(pid int) (procInfo, error) {
	v, err := p.vmm(pid)
	if err != nil {
		return procInfo{}, err
	}
	id := filepath.Base(filepath.Dir(filepath.Dir(v.apiSock)))
	info := procInfo{StartTime: uint64(pid) * 10, UID: p.f.JailerUID, Cgroup: "/firecracker/" + id,
		ExeDev: 1, ExeIno: 2, Console: v.consoleIno()}
	if p.change != nil {
		p.change(&info)
	}
	return info, nil
}

func (p *fakeProcs) attach(pid int) (Process, error) { return p.vmm(pid) }

func (p *fakeProcs) openConsole(pid int, ino uint64) (*os.File, error) {
	v, err := p.vmm(pid)
	if err != nil {
		return nil, err
	}
	if v.consoleIno() != ino {
		return nil, errors.New("another pipe")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.pipes = append(p.pipes, w)
	p.mu.Unlock()
	return r, nil
}

func (p *fakeProcs) peer(path string) (int, error) {
	for _, v := range p.ctl.vmmsCopy() {
		v.mu.Lock()
		uds := v.vsockPath
		v.mu.Unlock()
		if path == v.apiSock || uds != "" && path == v.hostPath(uds) {
			if p.peerOf != nil {
				return p.peerOf(path, v.pid()), nil
			}
			return v.pid(), nil
		}
	}
	return 0, os.ErrNotExist
}

func (p *fakeProcs) inCgroup(dir string) (pids []int) {
	for _, v := range p.ctl.vmmsCopy() {
		if !v.isDead() && filepath.Base(filepath.Dir(filepath.Dir(v.apiSock))) == filepath.Base(dir) {
			pids = append(pids, v.pid())
		}
	}
	return pids
}

func (p *fakeProcs) close() {
	for _, w := range p.pipes {
		w.Close()
	}
}

// jailedFake is a jailed runtime on fake VMMs. Only one sandbox at a time:
// the test's user can't give files to another.
func jailedFake(t *testing.T) (*Firecracker, *fakeVMMCtl, *fakeProcs) {
	t.Helper()
	f, ctl := fakeFirecracker(t)
	f.Jailer = "/usr/bin/jailer"
	f.JailerUID, f.JailerGID = os.Getuid(), os.Getgid()
	f.JailerChrootBase = f.DataDir
	f.CgroupRoot = t.TempDir()
	procs := &fakeProcs{ctl: ctl, f: f, boot: "boot-1"}
	t.Cleanup(procs.close)
	f.procs = procs
	return f, ctl, procs
}

// nextLife is the runtime of the node that starts after f's: on the same
// directories, with the same machine.
func nextLife(t *testing.T, f *Firecracker, procs *fakeProcs) *Firecracker {
	t.Helper()
	g := &Firecracker{Binary: f.Binary, Jailer: f.Jailer, JailerUID: f.JailerUID, JailerGID: f.JailerGID,
		JailerChrootBase: f.JailerChrootBase, CgroupRoot: f.CgroupRoot, KernelPath: f.KernelPath,
		TemplatesDir: f.TemplatesDir, DataDir: f.DataDir, FirecrackerVersion: "Firecracker v1.16.0",
		StartVMM: f.StartVMM, procs: procs}
	t.Cleanup(func() { g.Close() })
	if err := g.holdLeftovers(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return g
}

// startKept starts sb1 in f and returns what its node keeps of it, after the
// node let it go.
func startKept(t *testing.T, f *Firecracker, ctl *fakeVMMCtl) *Kept {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.CgroupRoot, "firecracker", "sb1"), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := f.EgressListen("sb1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}); err != nil {
		t.Fatal(err)
	}
	k, err := f.Keep("sb1")
	if err != nil {
		t.Fatal(err)
	}
	f.Release("sb1")
	for _, v := range ctl.vmmsCopy() {
		t.Cleanup(func() { v.Kill() })
	}
	return k
}

func guestAnswers(t *testing.T, f *Firecracker, id string) {
	t.Helper()
	c, err := f.Dial(t.Context(), id, 10000)
	if err != nil {
		t.Fatalf("the guest of %s: %v", id, err)
	}
	c.Close()
}

func TestFirecrackerAdoptsTheVMOfThePreviousNode(t *testing.T) {
	f, ctl, procs := jailedFake(t)
	k := startKept(t, f, ctl)
	if k.PID == 0 || k.BootID != "boot-1" || k.ExecName != "firecracker" || k.Console == 0 || !k.OwnMemory {
		t.Fatalf("kept %+v", k)
	}
	vmm := ctl.vmmsCopy()[0]
	if err := f.Close(); err != nil || vmm.isDead() {
		t.Fatalf("a released VMM went with its node: %v", err)
	}
	if err := newFCClient(f.layout("sb1").apiSock).patch(t.Context(), "/vm", fcVMState{State: "Paused"}); err != nil {
		t.Fatal(err)
	}
	// A node killed in the middle of a snapshot: the files, and a raised limit.
	jail := f.layout("sb1")
	for _, name := range []string{"snap.state", "snap.mem"} {
		if err := os.WriteFile(jail.hostPath(name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	limit := filepath.Join(f.CgroupRoot, "firecracker", "sb1", "memory.max")
	if err := os.WriteFile(limit, []byte("999999999999"), 0o600); err != nil {
		t.Fatal(err)
	}

	g := nextLife(t, f, procs)
	paused, err := g.Adopt(t.Context(), Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}, k)
	if err != nil || !paused {
		t.Fatalf("adopt: paused %v, %v", paused, err)
	}
	if b, _ := os.ReadFile(limit); string(b) != strconv.FormatInt(effectiveMemoryLimitBytes(Spec{MemoryMiB: 256}), 10) {
		t.Errorf("memory.max is %s", b)
	}
	for _, name := range []string{"snap.state", "snap.mem"} {
		if _, err := os.Stat(jail.hostPath(name)); !os.IsNotExist(err) {
			t.Errorf("%s of a snapshot is left: %v", name, err)
		}
	}
	if err := os.Remove(limit); err != nil {
		t.Fatal(err)
	}
	if err := g.SweepLeftovers(); err != nil || vmm.isDead() {
		t.Fatalf("the sweep took the adopted VMM: %v", err)
	}
	if err := g.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	guestAnswers(t, g, "sb1")
	// The snapshot says which Firecracker wrote it: the old one, still running.
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := g.Snapshot(t.Context(), "sb1", store, "s/")
	if err != nil || m.FirecrackerVersion != "Firecracker v1.15.0" {
		t.Fatalf("snapshot of an adopted VM: %+v %v", m, err)
	}
	// The next node may adopt it again.
	if _, err := g.Keep("sb1"); err != nil {
		t.Fatal(err)
	}
	if err := g.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if !vmm.isDead() {
		t.Error("Destroy left the adopted VMM running")
	}
	wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
	if _, err := os.Stat(filepath.Dir(limit)); !os.IsNotExist(err) {
		t.Errorf("the cgroup is left: %v", err)
	}
}

// Nothing in the jail, nor a PID alone, makes a process the sandbox's VMM.
func TestFirecrackerAdoptsNothingElse(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*Firecracker, *fakeProcs, *Kept)
		want   string
	}{
		{"machine restarted", func(_ *Firecracker, p *fakeProcs, _ *Kept) { p.boot = "boot-2" }, "machine restarted"},
		{"PID of another process", func(_ *Firecracker, p *fakeProcs, _ *Kept) {
			p.change = func(i *procInfo) { i.StartTime++ }
		}, "another one has its PID"},
		{"another program", func(_ *Firecracker, p *fakeProcs, _ *Kept) { p.change = func(i *procInfo) { i.ExeIno++ } }, "another program"},
		{"another user", func(_ *Firecracker, p *fakeProcs, _ *Kept) { p.change = func(i *procInfo) { i.UID++ } }, "user"},
		{"another cgroup", func(_ *Firecracker, p *fakeProcs, _ *Kept) {
			p.change = func(i *procInfo) { i.Cgroup = "/system.slice/x" }
		}, "cgroup"},
		{"another console", func(_ *Firecracker, p *fakeProcs, _ *Kept) { p.change = func(i *procInfo) { i.Console = 1 } }, "console"},
		{"socket of another process", func(_ *Firecracker, p *fakeProcs, _ *Kept) {
			p.peerOf = func(path string, pid int) int {
				if strings.HasSuffix(path, "v.sock") {
					return pid + 1
				}
				return pid
			}
		}, "v.sock is not its socket"},
		{"another Firecracker", func(f *Firecracker, _ *fakeProcs, _ *Kept) { f.Binary = "/opt/firecracker-v2" }, "this node runs"},
		{"no jailer", func(f *Firecracker, _ *fakeProcs, _ *Kept) { f.Jailer = "" }, "without its jailer"},
		{"another slot", func(_ *Firecracker, _ *fakeProcs, k *Kept) { k.Slot = 3 }, "no VMM of a previous process"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, ctl, procs := jailedFake(t)
			k := startKept(t, f, ctl)
			vmm := ctl.vmmsCopy()[0]
			g := nextLife(t, f, procs)
			c.change(g, procs, k)
			_, err := g.Adopt(t.Context(), Spec{ID: "sb1", DiskMiB: 1}, k)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("adopt: %v, want %q", err, c.want)
			}
			if vmm.isDead() {
				t.Fatal("a refused adoption killed the process")
			}
			if _, err := g.get("sb1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a refused sandbox is known: %v", err)
			}
			// What isn't adopted goes with its cgroup.
			if err := g.SweepLeftovers(); err != nil {
				t.Fatal(err)
			}
			wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
			if err := g.reserve("next"); err != nil || g.slots["next"] != 0 {
				t.Fatalf("the slot of a swept sandbox is still taken: %v %v", err, g.slots)
			}
		})
	}
}

// Sandboxes are adopted several at a time: one VMM still backs only one.
func TestFirecrackerAdoptsAVMOnce(t *testing.T) {
	f, ctl, procs := jailedFake(t)
	k := startKept(t, f, ctl)
	g := nextLife(t, f, procs)
	spec := Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}
	asked, answer := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	procs.peerOf = func(_ string, pid int) int {
		if calls.Add(1) == 1 {
			close(asked)
			<-answer
		}
		return pid
	}
	first := make(chan error, 1)
	go func() {
		_, err := g.Adopt(t.Context(), spec, k)
		first <- err
	}()
	select {
	case <-asked:
	case err := <-first:
		t.Fatalf("adopt: %v", err)
	}
	// The same VMM again, while the first adoption still looks at it.
	_, err := g.Adopt(t.Context(), spec, k)
	close(answer)
	if err == nil || !strings.Contains(err.Error(), "no VMM of a previous process") {
		t.Errorf("a second adoption of the same VMM: %v", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if err := g.SweepLeftovers(); err != nil || ctl.vmmsCopy()[0].isDead() {
		t.Fatalf("the sweep took the adopted VMM: %v", err)
	}
	guestAnswers(t, g, "sb1")
}

// Only the jails of the same Firecracker wait for their node; anything else a
// previous node left goes at once.
func TestFirecrackerHoldsOnlyWhatItCanAdopt(t *testing.T) {
	f, _ := fakeFirecracker(t)
	f.Jailer, f.JailerUID, f.JailerChrootBase = "/usr/bin/jailer", os.Getuid(), f.DataDir
	f.CgroupRoot = t.TempDir()
	dirs := map[string]string{
		"sb1":          filepath.Join(f.DataDir, "firecracker", "sb1", "root"),
		"template-ab":  filepath.Join(f.DataDir, "firecracker", "template-ab", "root"), // same slot as sb1
		"other":        filepath.Join(f.DataDir, "firecracker-v9", "sb2", "root"),
		"without jail": filepath.Join(f.DataDir, "sb3"),
		"bad id":       filepath.Join(f.DataDir, "firecracker", "-x", "root"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.holdLeftovers(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if len(f.leftovers) != 1 || f.slots["sb1"] != 0 {
		t.Fatalf("held %v, slots %v", f.leftovers, f.slots)
	}
	for name, d := range dirs {
		_, err := os.Stat(d)
		if kept := name == "sb1"; kept != (err == nil) {
			t.Errorf("%s: kept %v, %v", name, kept, err)
		}
	}
	if err := f.reserve("new"); err != nil || f.slots["new"] == 0 {
		t.Fatalf("a new sandbox got the slot of a held one: %v %v", err, f.slots)
	}
	if err := f.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dirs["sb1"]); !os.IsNotExist(err) {
		t.Errorf("the sweep left a jail: %v", err)
	}
	if _, ok := f.slots["sb1"]; ok {
		t.Error("the sweep kept the slot")
	}
}

func TestFirecrackerKeepsOnlyJailedVMs(t *testing.T) {
	f, _ := fakeFirecracker(t)
	f.procs = &fakeProcs{boot: "b"}
	if _, err := f.Create(t.Context(), Spec{ID: "plain", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Keep("plain"); !errors.Is(err, ErrNotKept) {
		t.Fatalf("keep without the jailer: %v", err)
	}
}

// An adopted VM hibernates as one this node started: its files go to the store
// without a copy, the VMM it adopted ends first, and the snapshot names the
// Firecracker that wrote it. It wakes on the disk of that snapshot.
func TestFirecrackerHibernatesAnAdoptedVM(t *testing.T) {
	f, ctl, procs := jailedFake(t)
	k := startKept(t, f, ctl)
	vmm := ctl.vmmsCopy()[0]
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	g := nextLife(t, f, procs)
	spec := Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}
	if paused, err := g.Adopt(t.Context(), spec, k); err != nil || paused {
		t.Fatalf("adopt: paused %v, %v", paused, err)
	}
	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.layout("sb1").hostPath("rootfs.ext4"), []byte("WRITTEN BY THE GUEST"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	st := hibernationStore(t, g)
	m, err := g.Hibernate(t.Context(), "sb1", st, "sandboxes/sb1/hibernate/")
	if err != nil {
		t.Fatal(err)
	}
	if n := st.puts.Load(); n != 1 {
		t.Errorf("hibernation wrote %d blobs, want only the manifest", n)
	}
	if !vmm.isDead() {
		t.Error("the adopted VMM still runs after its hibernation")
	}
	if m.FirecrackerVersion != "Firecracker v1.15.0" {
		t.Errorf("the snapshot of an adopted VM names %q, not the Firecracker that wrote it", m.FirecrackerVersion)
	}
	if err := g.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(g.CgroupRoot, "firecracker", "sb1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Wake(t.Context(), spec, st, m); err != nil {
		t.Fatal(err)
	}
	sameFile(t, g.layout("sb1").hostPath("rootfs.ext4"), blobPath(t, st, m.Parts["rootfs"]))
	if got := readFile(t, g.layout("sb1").hostPath("rootfs.ext4")); got != "WRITTEN BY THE GUEST" {
		t.Errorf("the woken disk has %q", got)
	}
	guestAnswers(t, g, "sb1")
	if err := g.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
}

// A VM that the node can't take back because of its record stays as it is, with
// its slot, through this process and for the next one.
func TestFirecrackerSparesAVMItCanNotAdopt(t *testing.T) {
	for _, known := range []bool{true, false} { // whether the record says which VMM it is
		f, ctl, procs := jailedFake(t)
		k := startKept(t, f, ctl)
		vmm := ctl.vmmsCopy()[0]
		dir := f.layout("sb1").dir
		g := nextLife(t, f, procs)
		said := k
		if !known {
			said = nil
		}
		if !g.Spare("sb1", said, "sb1") {
			t.Fatalf("known=%v: it says that no VM runs", known)
		}
		if err := g.SweepLeftovers(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); err != nil || vmm.isDead() {
			t.Fatalf("known=%v: the sweep took it: %v", known, err)
		}
		if _, err := g.Keep("sb1"); !errors.Is(err, ErrNotFound) {
			t.Errorf("known=%v: it is a sandbox of this node: %v", known, err)
		}
		if _, err := g.Adopt(t.Context(), Spec{ID: "sb1"}, k); err == nil {
			t.Errorf("known=%v: adopted after all", known)
		}
		if err := g.reserve("sb1"); err == nil {
			t.Errorf("known=%v: another VM got its name", known)
		}
		if err := g.reserve("next"); err != nil || g.slots["next"] == k.Slot {
			t.Errorf("known=%v: another VM got its slot: %v %v", known, err, g.slots)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); err != nil || vmm.isDead() {
			t.Fatalf("known=%v: it went with the node: %v", known, err)
		}

		h := nextLife(t, f, procs)
		if _, err := h.Adopt(t.Context(), Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}, k); err != nil {
			t.Fatalf("known=%v: the next node can't adopt it: %v", known, err)
		}
		guestAnswers(t, h, "sb1")
	}
}

// Destroy ends a VM that was spared, and gives its slot away only then.
func TestFirecrackerDestroysASparedVM(t *testing.T) {
	f, ctl, procs := jailedFake(t)
	k := startKept(t, f, ctl)
	g := nextLife(t, f, procs)
	if !g.Spare("sb1", k, "sb1") {
		t.Fatal("not spared")
	}
	// Something in its cgroup that can't be removed yet.
	stays := filepath.Join(f.CgroupRoot, "firecracker", "sb1", "child")
	if err := os.Mkdir(stays, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := g.Destroy(t.Context(), "sb1"); err == nil {
		t.Fatal("Destroy hides that something is left")
	}
	if g.slots["sb1"] != k.Slot || g.reserve("sb1") == nil {
		t.Errorf("its slot or its name is free too early: %v", g.slots)
	}
	if err := os.Remove(stays); err != nil {
		t.Fatal(err)
	}
	if err := g.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
	if err := g.reserve("next"); err != nil || g.slots["next"] != k.Slot {
		t.Errorf("its slot is still taken: %v %v", err, g.slots)
	}
	if err := g.Destroy(t.Context(), "sb1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("destroyed twice: %v", err)
	}
}

// Only a VM that runs is spared, and only the one of the record.
func TestFirecrackerSparesNothingElse(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*fakeProcs, *fakeVMM, *Kept) *Kept
		names  []string
	}{
		{"machine restarted", func(p *fakeProcs, _ *fakeVMM, k *Kept) *Kept { p.boot = "boot-2"; return k }, []string{"sb1"}},
		{"PID of another process", func(p *fakeProcs, _ *fakeVMM, k *Kept) *Kept {
			p.change = func(i *procInfo) { i.StartTime++ }
			return k
		}, []string{"sb1"}},
		{"another slot", func(_ *fakeProcs, _ *fakeVMM, k *Kept) *Kept { k.Slot = 3; return k }, []string{"sb1"}},
		{"VMM ended", func(_ *fakeProcs, v *fakeVMM, k *Kept) *Kept { v.Kill(); return k }, []string{"sb1"}},
		{"VMM ended, unreadable record", func(_ *fakeProcs, v *fakeVMM, _ *Kept) *Kept { v.Kill(); return nil }, []string{"sb1"}},
		{"another sandbox's", func(*fakeProcs, *fakeVMM, *Kept) *Kept { return nil }, []string{"sb2", "sb2-b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, ctl, procs := jailedFake(t)
			k := startKept(t, f, ctl)
			g := nextLife(t, f, procs)
			if g.Spare(c.names[0], c.change(procs, ctl.vmmsCopy()[0], k), c.names...) {
				t.Fatal("spared")
			}
			if err := g.SweepLeftovers(); err != nil {
				t.Fatal(err)
			}
			wantNoEntries(t, filepath.Join(f.DataDir, "firecracker"))
		})
	}
}

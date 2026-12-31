package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const testReadyMemory = 100 << 20 // of each ready VM

// readyFirecracker is warmFirecracker with n ready VMs of the default size.
func readyFirecracker(t *testing.T, n int, onRequest func(v *fakeVMM, r *http.Request)) (*Firecracker, *fakeVMMCtl) {
	t.Helper()
	f, ctl := warmFirecracker(t, onRequest)
	openReady(t, f, n, 0)
	waitReady(t, f, n)
	return f, ctl
}

func openReady(t *testing.T, f *Firecracker, n, memMiB int) {
	t.Helper()
	f.warm.pause = time.Millisecond
	openWarm(t, f)
	waitWarm(t, f)
	p := &f.ready
	p.pause, p.check = 5*time.Millisecond, 10*time.Millisecond
	if p.room == nil {
		p.room = func() (Room, error) { return Room{DiskBytes: 1 << 40, MemoryBytes: 1 << 40}, nil }
	}
	p.memory = func(*fcInst) int64 { return testReadyMemory }
	f.openReady(n, memMiB)
	t.Cleanup(f.closeReady)
}

func readyIDs(f *Firecracker) (ids []string) {
	f.ready.mu.Lock()
	defer f.ready.mu.Unlock()
	for _, vms := range f.ready.vms {
		for _, vm := range vms {
			ids = append(ids, vm.id)
		}
	}
	return ids
}

func waitReady(t *testing.T, f *Firecracker, n int) []string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		ids := readyIDs(f)
		if len(ids) == n {
			return ids
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d ready VMs, want %d", len(ids), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// stopFilling keeps the ready VMs there are, and makes no more.
func stopFilling(f *Firecracker) {
	f.ready.stop()
	f.ready.loop.Wait()
}

// listenEgress listens as the node does before a create, and answers "egress".
func listenEgress(t *testing.T, f *Firecracker, id string) {
	t.Helper()
	ln, err := f.EgressListen(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "egress")
			c.Close()
		}
	}()
}

// wantEgress connects where the VMM of the sandbox would for its guest.
func wantEgress(t *testing.T, f *Firecracker, id string) {
	t.Helper()
	c, err := net.Dial("unix", f.layout(id).hostPath("v.sock_10001"))
	if err != nil {
		t.Errorf("%s has no egress: %v", id, err)
		return
	}
	defer c.Close()
	if b, _ := io.ReadAll(c); string(b) != "egress" {
		t.Errorf("the egress of %s says %q", id, b)
	}
}

func TestCreateTakesAReadyVM(t *testing.T) {
	f, ctl := readyFirecracker(t, 2, nil)
	before := readyIDs(f)
	for _, id := range before {
		in, err := f.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if !in.paused || in.spec.Env != nil || in.spec.CACert != nil || in.spec.Name != "" {
			t.Errorf("a ready VM runs or belongs to somebody: paused %t, %+v", in.paused, in.spec)
		}
		if _, err := os.Lstat(in.layout.hostPath("v.sock_10001")); !os.IsNotExist(err) {
			t.Errorf("a ready VM has a way out: %v", err)
		}
		c, done := f.agent(id)
		if _, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "true"}); err == nil {
			t.Error("a ready VM runs commands")
		}
		done()
	}
	stopFilling(f)
	ctl.takeCalls()

	listenEgress(t, f, "sb-one")
	inst, err := f.Create(t.Context(), Spec{ID: "sb-one", Env: map[string]string{"MINE": "one"}})
	if err != nil {
		t.Fatal(err)
	}
	if calls := ctl.takeCalls(); len(calls) != 1 || calls[0].Path != "/vm" {
		t.Errorf("the create asked its VMM for %v, want only to resume", calls)
	}
	if inst.ID != "sb-one" || !inst.GuestTold || inst.StartedAt.IsZero() {
		t.Errorf("instance %+v", inst)
	}
	if got := warmExec(t, f, "sb-one", "echo $MINE $SAFEPIT_SANDBOX_ID"); got != "one sb-one" {
		t.Errorf("its environment is %q", got)
	}
	wantEgress(t, f, "sb-one")
	if _, err := f.Create(t.Context(), Spec{ID: "sb-one"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a second sandbox with its id: %v", err)
	}
	if st, ok := f.ReadyVMs(); !ok || st.VMs != 1 || st.Served != 1 || st.Missed != 0 || st.MemoryBytes != testReadyMemory {
		t.Errorf("stats %+v %t", st, ok)
	}

	// What it becomes is a sandbox like any other: nothing of it is used again.
	vm := f.vmName("sb-one")
	if !slices.Contains(before, vm) || slices.Contains(readyIDs(f), vm) {
		t.Errorf("made from %s, of %v", vm, before)
	}
	dir := f.layout("sb-one").sandboxDir
	if err := f.Destroy(t.Context(), "sb-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("its files are still there: %v", err)
	}
	if f.isKnown(vm) || f.vmName("sb-one") != "sb-one" {
		t.Error("its VM is still known")
	}
	if len(f.slots) != 1 {
		t.Errorf("slots %v, want only that of the other ready VM", f.slots)
	}
}

// Every ready VM is an exact copy of one VM, random generator included. Each
// sandbox made of one gets random bytes of its own, the time, its name and its
// secrets, once, before its agent does anything else.
func TestReadyVMsGetIdentitiesOfTheirOwn(t *testing.T) {
	var mu sync.Mutex
	told := map[*fakeVMM][]proto.IdentityRequest{}
	f, _ := readyFirecracker(t, 4, func(v *fakeVMM, r *http.Request) {
		if r.URL.Path != "/v1/identity" {
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var req proto.IdentityRequest
		if err := json.Unmarshal(b, &req); err != nil {
			t.Error(err)
		}
		mu.Lock()
		told[v] = append(told[v], req)
		mu.Unlock()
	})
	if len(told) != 0 {
		t.Fatal("a ready VM has an identity before a sandbox needs it")
	}
	stopFilling(f)
	from := time.Now()
	for i := range 4 {
		id := fmt.Sprintf("sb%d", i)
		if _, err := f.Create(t.Context(), Spec{ID: id, Name: "name-" + id, Env: map[string]string{"SECRET": id}, HoldStart: true}); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ := f.ReadyVMs(); st.Served != 4 {
		t.Fatalf("%d creates got a ready VM, want 4", st.Served)
	}
	entropy, names := map[string]bool{}, map[string]bool{}
	for _, reqs := range told {
		if len(reqs) != 1 {
			t.Fatalf("one VM got %d identities", len(reqs))
		}
		r := reqs[0]
		if len(r.Entropy) != 64 || entropy[string(r.Entropy)] || bytes.Equal(r.Entropy, make([]byte, 64)) {
			t.Errorf("random bytes %x are not its own", r.Entropy)
		}
		if at := time.Unix(0, r.UnixNano); at.Before(from) || at.After(time.Now()) {
			t.Errorf("its clock is %v", at)
		}
		if r.Env["SAFEPIT_SANDBOX_ID"] != r.Hostname || "name-"+r.Env["SECRET"] != r.Hostname || !r.HoldStart {
			t.Errorf("identity %+v", r)
		}
		entropy[string(r.Entropy)], names[r.Hostname] = true, true
	}
	if len(entropy) != 4 || len(names) != 4 {
		t.Errorf("%d VMs, %d names, want 4", len(entropy), len(names))
	}
}

// More creates at once than ready VMs: the others restore the snapshot.
func TestCreatesBeyondTheReadyVMs(t *testing.T) {
	f, _ := readyFirecracker(t, 2, nil)
	stopFilling(f)
	createAtOnce(t, f, 6)
	if st, _ := f.ReadyVMs(); st.Served != 2 || st.Missed != 4 || st.VMs != 0 {
		t.Errorf("stats %+v, want 2 served and 4 missed", st)
	}
	seen := map[string]bool{}
	for i := range 6 {
		id := fmt.Sprintf("sb%d", i)
		if vm := f.vmName(id); seen[vm] {
			t.Errorf("two sandboxes are the VM %s", vm)
		} else {
			seen[vm] = true
		}
		if got := warmExec(t, f, id, "echo $SAFEPIT_SANDBOX_ID"); got != id {
			t.Errorf("%s says it is %s", id, got)
		}
	}
}

// A ready VM that is gone or does not answer costs the create nothing but time.
func TestCreateDoesWithoutABrokenReadyVM(t *testing.T) {
	for name, damage := range map[string]func(f *Firecracker, ctl *fakeVMMCtl){
		"its VMM is dead": func(f *Firecracker, ctl *fakeVMMCtl) {
			for _, v := range ctl.vmmsCopy() {
				v.Kill()
			}
		},
		"its guest is gone": func(f *Firecracker, ctl *fakeVMMCtl) {
			for _, v := range ctl.vmmsCopy() {
				if !v.isDead() {
					v.mux.Close()
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := readyFirecracker(t, 1, nil)
			stopFilling(f)
			damage(f, ctl)
			ctl.takeCalls()
			listenEgress(t, f, "sb1")
			inst, err := f.Create(t.Context(), Spec{ID: "sb1", Env: map[string]string{"MINE": "1"}})
			if err != nil {
				t.Fatal(err)
			}
			if n := called(ctl.takeCalls(), "/snapshot/load"); n != 1 || !inst.GuestTold {
				t.Errorf("%d snapshots loaded, want the sandbox restored from one", n)
			}
			if got := warmExec(t, f, "sb1", "echo $MINE $SAFEPIT_SANDBOX_ID"); got != "1 sb1" {
				t.Errorf("its environment is %q", got)
			}
			wantEgress(t, f, "sb1")
			if f.vmName("sb1") != "sb1" || f.isKnown(readyPrefix) {
				t.Error("the broken VM is still there")
			}
			if st, _ := f.ReadyVMs(); st.Served != 0 || st.Missed != 1 {
				t.Errorf("stats %+v", st)
			}
			// The template snapshot is not to blame.
			if got := waitWarm(t, f); len(got) != 1 {
				t.Errorf("snapshots %v", got)
			}
		})
	}
}

func TestNoReadyVMsUnlessAskedFor(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	ctl.takeCalls()
	if _, err := f.Create(t.Context(), Spec{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if n := called(ctl.takeCalls(), "/snapshot/load"); n != 1 {
		t.Errorf("%d snapshots loaded, want 1", n)
	}
	if st, on := f.ReadyVMs(); on || st.VMs != 0 || st.Missed != 0 {
		t.Errorf("stats %+v %t", st, on)
	}
}

// The VMs of a template that changed, or is gone, are of no use to anyone.
func TestReadyVMsGoWithTheirTemplate(t *testing.T) {
	f, _ := readyFirecracker(t, 2, nil)
	old := readyIDs(f)
	rootfs := filepath.Join(f.TemplatesDir, "base", "rootfs.ext4")
	if err := os.WriteFile(rootfs, []byte("NEW CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(t, f, 0)
	// This one boots, and has the snapshot of the new template made.
	if _, err := f.Create(t.Context(), Spec{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	waitWarm(t, f)
	for _, id := range waitReady(t, f, 2) {
		if slices.Contains(old, id) {
			t.Errorf("%s is of the old template", id)
		}
		if b, err := diskStart(f.layout(id).hostPath("rootfs.ext4")); err != nil || !strings.HasPrefix(string(b), "NEW CONTENT") {
			t.Errorf("its disk has %.20q, %v", b, err)
		}
	}
	if err := os.RemoveAll(filepath.Dir(rootfs)); err != nil {
		t.Fatal(err)
	}
	waitReady(t, f, 0)
}

// The sizes used recently share the ready VMs.
func TestReadyVMsOfTheSizesInUse(t *testing.T) {
	f, _ := readyFirecracker(t, 3, nil)
	count := func() map[int]int {
		st, _ := f.ReadyVMs()
		got := map[int]int{}
		for _, s := range st.Sizes {
			got[s.MemoryMiB] = s.VMs
		}
		return got
	}
	want := func(want map[int]int) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !mapsEqual(count(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("ready VMs by memory: %v, want %v", count(), want)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	want(map[int]int{proto.DefaultMemoryMiB: 3})
	for i := range 3 { // the first boots
		if _, err := f.Create(t.Context(), Spec{ID: fmt.Sprintf("large%d", i), MemoryMiB: 2048}); err != nil {
			t.Fatal(err)
		}
		waitWarm(t, f)
	}
	want(map[int]int{proto.DefaultMemoryMiB: 1, 2048: 2})
	// Nobody has asked for the first size in a while.
	f.warm.mu.Lock()
	for _, tpl := range f.warm.templates {
		if tpl.shape.MemoryMiB == 0 {
			tpl.used = time.Now().Add(-2 * readyUnused)
		}
	}
	f.warm.mu.Unlock()
	want(map[int]int{2048: 3})
}

func mapsEqual(a, b map[int]int) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func TestReadyVMsStayWithinTheirMemory(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	var free atomic.Int64
	free.Store(1 << 40)
	f.ready.room = func() (Room, error) { return Room{DiskBytes: 1 << 40, MemoryBytes: free.Load()}, nil }
	openReady(t, f, 8, 450) // MiB; each takes 100, and is expected to take less than 450
	waitReady(t, f, 4)
	made := len(ctl.vmmsCopy())
	time.Sleep(10 * f.ready.check)
	if n := len(ctl.vmmsCopy()); n != made {
		t.Errorf("%d VMs were made for nothing: there is no memory for them", n-made)
	}
	if st, _ := f.ReadyVMs(); st.VMs != 4 || st.MemoryBytes != 4*testReadyMemory {
		t.Errorf("%d VMs hold %d MiB, more than they may", st.VMs, st.MemoryBytes>>20)
	}
	room, err := f.Room()
	if raw, rawErr := roomIn(f.DataDir); err != nil || rawErr != nil || raw.MemoryBytes >= 0 && room.MemoryBytes < raw.MemoryBytes/2+4*testReadyMemory {
		t.Errorf("room %+v of %+v: what ready VMs hold is there for sandboxes", room, raw)
	}
	// The machine runs out of memory: they go, and none is made.
	free.Store(readySpareMemory - 1)
	waitReady(t, f, 0)
	free.Store(readySpareMemory + 1)
	time.Sleep(10 * f.ready.check)
	waitReady(t, f, 0)
	if f.isKnown(readyPrefix) {
		t.Error("a dropped VM is still there")
	}
	free.Store(1 << 40)
	waitReady(t, f, 4)
}

// While a sandbox starts, no VM is made ready.
func TestReadyVMsWaitForSandboxes(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	f.launching.Add(1)
	openReady(t, f, 1, 0)
	ctl.takeCalls()
	time.Sleep(20 * f.ready.check)
	if calls := ctl.takeCalls(); len(calls) != 0 || len(readyIDs(f)) != 0 {
		t.Errorf("a VM is being made: %v", calls)
	}
	f.launching.Add(-1)
	waitReady(t, f, 1)
}

func TestCloseEndsReadyVMs(t *testing.T) {
	f, ctl := readyFirecracker(t, 3, nil)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * f.ready.check) // none is made any more either
	for _, v := range ctl.vmmsCopy() {
		if !v.isDead() {
			t.Error("a VMM still runs")
		}
	}
	names, err := leftovers(f.DataDir)
	if err != nil || len(names) != 0 {
		t.Errorf("left: %v %v", names, err)
	}
}

// A node that is killed leaves its ready VMs too. The next one can't know what
// became of them: it removes them.
func TestReadyVMsOfAPreviousNodeAreRemoved(t *testing.T) {
	f, _, procs := jailedFake(t)
	openReady(t, f, 1, 0)
	vm := waitReady(t, f, 1)[0]
	stopFilling(f)
	f.Release(vm) // f forgets it, as if it had been killed
	g := nextLife(t, f, procs)
	if _, err := os.Stat(g.layoutOf(vm).dir); err != nil {
		t.Fatal(err)
	}
	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(g.layoutOf(vm).sandboxDir); !os.IsNotExist(err) || len(g.slots) != 0 {
		t.Errorf("the ready VM is still there: %v, slots %v", err, g.slots)
	}
}

// A node that ends leaves its sandboxes to the next one, those made from ready
// VMs too.
func TestAdoptASandboxMadeFromAReadyVM(t *testing.T) {
	f, _, procs := jailedFake(t)
	// The user running the test can only give files to itself: slot 0, so there
	// is one VM at a time.
	openReady(t, f, 1, 0)
	vm := waitReady(t, f, 1)[0]
	stopFilling(f)
	listenEgress(t, f, "sb1")
	spec := Spec{ID: "sb1"}
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.cgroup("sb1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(f.cgroup("sb1")) != vm {
		t.Errorf("its cgroup is %s, want that of %s", f.cgroup("sb1"), vm)
	}
	k, err := f.Keep("sb1")
	if err != nil {
		t.Fatal(err)
	}
	if k.VM != vm {
		t.Fatalf("the record names the VM %q, want %q", k.VM, vm)
	}
	f.Release("sb1")

	// Its name says nothing about whose it is; the jail does, for a node that
	// can't read the record.
	other := nextLife(t, f, procs)
	if other.Spare("sb2", nil, "sb2", "sb2-b") {
		t.Error("spared for another sandbox")
	}
	if !other.Spare("sb1", nil, "sb1", "sb1-b") {
		t.Error("not found without its record")
	}
	if err := other.SweepLeftovers(); err != nil || other.slots[vm] != k.Slot {
		t.Errorf("not spared: %v, slots %v", err, other.slots)
	}

	g := nextLife(t, f, procs)
	wrong := *k
	wrong.VM = "../" + vm
	if _, err := g.Adopt(t.Context(), spec, &wrong); err == nil {
		t.Fatal("adopted a VM with a path for a name")
	}
	wrong.VM = ""
	if _, err := g.Adopt(t.Context(), spec, &wrong); err == nil {
		t.Fatal("adopted a VM that is not there")
	}
	if paused, err := g.Adopt(t.Context(), spec, k); err != nil || paused {
		t.Fatalf("adopt: paused %t, %v", paused, err)
	}
	if _, err := g.Adopt(t.Context(), Spec{ID: "sb2"}, k); err == nil {
		t.Error("two sandboxes have one VM")
	}
	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	if g.vmName("sb1") != vm || len(g.slots) != 1 {
		t.Errorf("sb1 is the VM %s; slots %v", g.vmName("sb1"), g.slots)
	}
	guestAnswers(t, g, "sb1")
	// Its node listens for its egress again, in the jail of the VM.
	listenEgress(t, g, "sb1")
	wantEgress(t, g, "sb1")
	again, err := g.Keep("sb1")
	if err != nil || again.VM != vm {
		t.Errorf("kept again: %+v %v", again, err)
	}
	if err := g.Destroy(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if names, _ := filepath.Glob(filepath.Join(g.DataDir, "firecracker", "*")); len(names) != 0 {
		t.Errorf("left: %v", names)
	}
}

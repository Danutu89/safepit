//go:build linux

package runtime

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// vmmFile reads a file of the VMM of a sandbox in /proc.
func vmmFile(t *testing.T, f *Firecracker, id, name string) string {
	t.Helper()
	in, err := f.get(id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", in.proc.(*execProcess).pid(), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// residentMiB is the memory of the host that the VMM of a sandbox holds.
func residentMiB(t *testing.T, f *Firecracker, id string) int {
	t.Helper()
	_, rest, _ := strings.Cut(vmmFile(t, f, id, "smaps_rollup"), "\nRss:")
	var kib int
	if n, _ := fmt.Sscanf(rest, "%d kB", &kib); n != 1 {
		t.Fatal("no Rss in smaps_rollup")
	}
	return kib >> 10
}

// memoryUser fills the memory of a guest with blocks of 64 MiB that are all
// different, and says whether they still are what it wrote.
type memoryUser struct {
	t  *testing.T
	c  *guest.Client
	id string
}

func (m memoryUser) sh(what, script string) string {
	m.t.Helper()
	from := time.Now()
	r := realShell(m.t, m.c, script)
	if r.ExitCode != 0 {
		m.t.Fatalf("%s: %s: %+v", m.id, what, r)
	}
	m.t.Logf("%s: %s: %s", m.id, what, time.Since(from).Round(time.Millisecond))
	return r.Stdout
}

func (m memoryUser) fill(mib int) {
	m.t.Helper()
	m.sh(fmt.Sprintf("write %d MiB", mib), fmt.Sprintf(`set -e
		mount -o remount,size=90%% /dev/shm 2>/dev/null || mount -t tmpfs -o size=90%% tmpfs /dev/shm
		cd /dev/shm; [ -e seed ] || dd if=/dev/urandom of=seed bs=1M count=64 2>/dev/null
		for i in $(seq 100 %d); do { printf %%s $i; tail -c +4 seed; } > b$i; done`, 99+mib/64))
}

func (m memoryUser) check(mib int) {
	m.t.Helper()
	m.sh(fmt.Sprintf("read %d MiB", mib), fmt.Sprintf(`cd /dev/shm
		for i in $(seq 100 %d); do
			[ "$(head -c 3 b$i)" = $i ] && cmp -i 3 seed b$i || { echo "block $i changed" >&2; exit 1; }
		done`, 99+mib/64))
}

func (m memoryUser) free() {
	m.t.Helper()
	m.sh("free it", "rm /dev/shm/b*")
}

// bigGuests has a place for each guest that fills gigabytes at the same time. A
// machine of CI has 16 GiB, and a node that finds too little memory free fills
// none at a wake.
var bigGuests = make(chan struct{}, 2)

// besideOthers lets a test that mostly waits for the memory of its guest to come
// back run next to others, once those that measure or need the machine are done.
func besideOthers(t *testing.T) {
	t.Helper()
	t.Parallel()
	bigGuests <- struct{}{}
	t.Cleanup(func() { <-bigGuests })
}

const (
	much = 3072 // MiB, more than the node fills at a wake
	idle = 1024 // what the VMM may hold when that is free
)

// again frees what the guest has, and uses the same memory again once the host
// got it back.
func (m memoryUser) again(f *Firecracker, mib int) {
	m.t.Helper()
	held := residentMiB(m.t, f, m.id)
	m.free()
	comesBack(m.t, f, m.id, min(idle, held-mib*3/4))
	m.fill(mib)
	m.check(mib)
	if r := realShell(m.t, m.c, "dmesg | grep -iE 'bug:|stall|blocked for|out of memory|balloon'"); r.Stdout != "" {
		m.t.Errorf("%s: the guest kernel says: %s", m.id, r.Stdout)
	}
}

// comesBack waits until the VMM holds at most want, and says how long it took.
func comesBack(t *testing.T, f *Firecracker, id string, want int) {
	t.Helper()
	from, held := time.Now(), residentMiB(t, f, id)
	for now := held; now > want; now = residentMiB(t, f, id) {
		if time.Since(from) > 45*time.Second {
			t.Fatalf("%s: the VMM still holds %d MiB of %d, want at most %d", id, now, held, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("%s: the VMM held %d MiB, and %d after %s", id, held, residentMiB(t, f, id), time.Since(from).Round(100*time.Millisecond))
}

// settles waits until the VMM holds the same for some rounds of reporting.
func settles(t *testing.T, f *Firecracker, id string) {
	t.Helper()
	from, held, since := time.Now(), residentMiB(t, f, id), time.Now()
	for time.Since(since) < 5*time.Second && time.Since(from) < 45*time.Second {
		time.Sleep(100 * time.Millisecond)
		if now := residentMiB(t, f, id); now < held-4 || now > held+4 {
			held, since = now, time.Now()
		}
	}
	t.Logf("%s: the VMM holds %d MiB in the end", id, held)
}

// Memory that a guest frees goes back to the host, and the guest can use it
// again: in a VM that booted, that was restored from the template's snapshot,
// woken with its memory filled by the node or mapped by the VMM, and forked. A
// guest that waited for a page which nobody brings would hang here.
func TestRealFirecrackerFreedMemoryGoesBack(t *testing.T) {
	besideOthers(t)
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	store, err := snapshot.NewDisk(f.DataDir + "/store")
	if err != nil {
		t.Fatal(err)
	}
	user := func(id string) memoryUser { return memoryUser{t, realFCGuest(t, f, id), id} }
	again := func(id string, mib int) { t.Helper(); user(id).again(f, mib) }
	var made []*snapshot.Manifest
	sleep := func(spec Spec) (mem int64) {
		t.Helper()
		var m *snapshot.Manifest
		step(t, spec.ID+": hibernate", func() (err error) {
			m, err = f.Hibernate(t.Context(), spec.ID, store, fmt.Sprintf("%s-%d/", spec.ID, len(made)))
			return err
		})
		made = append(made, m)
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		blob, err := store.LocalPath(m.Part("mem"))
		if err != nil {
			t.Fatal(err)
		}
		mem = onHostMiB(t, blob)
		t.Logf("%s: its memory file has %d MiB", spec.ID, mem)
		return mem
	}
	wake := func(spec Spec, filled bool) {
		t.Helper()
		step(t, spec.ID+": wake", func() error { _, err := f.Wake(t.Context(), spec, store, made[len(made)-1]); return err })
		if in, err := f.get(spec.ID); err != nil || in.ownMemory != filled {
			t.Errorf("%s: memory filled by the node: %t, want %t (%v)", spec.ID, in.ownMemory, filled, err)
		}
		t.Logf("%s: the VMM holds %d MiB after the wake", spec.ID, residentMiB(t, f, spec.ID))
	}
	create := func(spec Spec, restored bool) {
		t.Helper()
		var inst *Instance
		step(t, spec.ID+": create", func() (err error) { inst, err = f.Create(t.Context(), spec); return err })
		if inst.GuestTold != restored {
			t.Fatalf("%s: restored %t, want %t", spec.ID, inst.GuestTold, restored)
		}
		t.Logf("%s: the VMM holds %d MiB when new", spec.ID, residentMiB(t, f, spec.ID))
	}

	spec := Spec{ID: "ramboot", VCPUs: 2, MemoryMiB: 8192}
	create(spec, false)
	defer f.Destroy(context.Background(), spec.ID)
	user(spec.ID).fill(much)
	again(spec.ID, much)
	user(spec.ID).free()
	comesBack(t, f, spec.ID, idle)
	settles(t, f, spec.ID)
	if mem := sleep(spec); mem > idle {
		t.Errorf("the memory file has %d MiB after %d were freed", mem, much)
	}
	wake(spec, true)
	user(spec.ID).fill(much)
	again(spec.ID, much)
	user(spec.ID).free()
	comesBack(t, f, spec.ID, idle)

	const some = 512
	user(spec.ID).fill(some)
	fork := Spec{ID: "ramfork", VCPUs: spec.VCPUs, MemoryMiB: spec.MemoryMiB}
	step(t, "fork", func() error { _, err := f.Fork(t.Context(), spec.ID, fork, func() {}); return err })
	defer f.Destroy(context.Background(), fork.ID)
	user(fork.ID).check(some)
	again(fork.ID, some)
	user(spec.ID).check(some)
	if err := f.Destroy(t.Context(), fork.ID); err != nil {
		t.Fatal(err)
	}

	// Asleep with more in use than the node fills: the VMM maps the file.
	user(spec.ID).fill(much)
	if mem := sleep(spec); mem < much {
		t.Errorf("the memory file has %d MiB with %d in use", mem, much)
	}
	wake(spec, false)
	user(spec.ID).check(much)
	again(spec.ID, much)
	if err := f.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	waitWarm(t, f)
	warm := Spec{ID: "ramwarm", VCPUs: spec.VCPUs, MemoryMiB: spec.MemoryMiB}
	create(warm, true)
	defer f.Destroy(context.Background(), warm.ID)
	user(warm.ID).fill(much)
	again(warm.ID, much)
	limitStays(t, f, warm)
}

// limitStays checks that the limit of a VMM is still the memory of its guest and
// what the VMM itself needs.
func limitStays(t *testing.T, f *Firecracker, spec Spec) {
	t.Helper()
	_, cg := vmmProcess(t, f.vmName(spec.ID))
	b, err := os.ReadFile("/sys/fs/cgroup" + cg + "/memory.max")
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa((spec.MemoryMiB+64+fcWriteRoomMiB)<<20) {
		t.Errorf("%s: memory.max %q %v", spec.ID, b, err)
	}
}

// A ready VM waits with the balloon of its snapshot, and the sandbox made from it
// gives memory back like any other.
func TestRealFirecrackerReadyVMGivesMemoryBack(t *testing.T) {
	besideOthers(t)
	f := realFirecracker(t, Options{ReadyVMs: 1})
	spec := Spec{ID: "ramready", VCPUs: 2, MemoryMiB: 8192}
	realReady(t, f, spec, 1)
	stopFilling(f)
	vm := readyIDs(f)[0]
	_, api, err := f.apiFor(vm)
	if err != nil {
		t.Fatal(err)
	}
	var got fcBalloon
	err = api.do(t.Context(), http.MethodGet, "/balloon", nil, &got)
	api.close()
	if want := (fcBalloon{DeflateOnOOM: true, FreePageReporting: true}); err != nil || got != want {
		t.Fatalf("the balloon of a ready VM is %+v, want %+v (%v)", got, want, err)
	}
	t.Logf("%s: the VMM holds %d MiB while it waits", vm, residentMiB(t, f, vm))

	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	defer f.Destroy(context.Background(), spec.ID)
	if f.vmName(spec.ID) != vm {
		t.Fatalf("the sandbox is the VM %s, want %s", f.vmName(spec.ID), vm)
	}
	u := memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}
	u.fill(much)
	u.again(f, much)
	u.free()
	comesBack(t, f, spec.ID, idle)
	settles(t, f, spec.ID)
	limitStays(t, f, spec)
}

// Without reporting the VMM keeps all of it, which is what the other test is
// compared with.
func TestRealFirecrackerFreedMemoryStaysWithoutReporting(t *testing.T) {
	besideOthers(t)
	f := realFirecracker(t, Options{NoFreePageReporting: true, NoTemplateSnapshots: true})
	spec := Spec{ID: "ramkept", VCPUs: 2, MemoryMiB: 8192}
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	defer f.Destroy(context.Background(), spec.ID)
	u := memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}
	fresh := residentMiB(t, f, spec.ID)
	u.fill(3072)
	full := residentMiB(t, f, spec.ID)
	u.free()
	time.Sleep(20 * time.Second) // longer than the other test waits for it
	kept := residentMiB(t, f, spec.ID)
	t.Logf("the VMM holds %d MiB when new, %d when full, %d after 20 s with that free", fresh, full, kept)
	if kept < 3072 {
		t.Errorf("%d MiB: it went back without the balloon", kept)
	}
}

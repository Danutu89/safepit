package runtime

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// warmFirecracker is a runtime with template snapshots whose guests are real
// agents: locked in the VM of a template and in every copy of it. onRequest sees
// what they are asked.
func warmFirecracker(t *testing.T, onRequest func(v *fakeVMM, r *http.Request)) (*Firecracker, *fakeVMMCtl) {
	t.Helper()
	f, ctl := fakeFirecracker(t)
	ctl.newGuest = func(v *fakeVMM) http.Handler {
		// Called with v.mu held.
		s, err := guest.New(guest.Config{Root: t.TempDir(), StateDir: t.TempDir(), Locked: v.locked})
		if err != nil {
			t.Error(err)
			return http.NotFoundHandler()
		}
		t.Cleanup(func() { s.Close() })
		h := s.ControlHandler()
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if onRequest != nil {
				onRequest(v, r)
			}
			h.ServeHTTP(w, r)
		})
	}
	return f, ctl
}

func openWarm(t *testing.T, f *Firecracker) {
	t.Helper()
	// The binary is one of the things a snapshot depends on.
	f.Binary = filepath.Join(filepath.Dir(f.KernelPath), "firecracker")
	if _, err := os.Stat(f.Binary); err != nil {
		if err := os.WriteFile(f.Binary, []byte("BINARY"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if f.warm.room == nil { // not that of the machine the test runs on
		f.warm.room = func() (Room, error) { return Room{DiskBytes: 1 << 40, MemoryBytes: 1 << 40}, nil }
	}
	if err := f.openWarm(); err != nil {
		t.Fatal(err)
	}
	f.startWarm()
	t.Cleanup(f.closeWarm)
}

// waitWarm waits for the build that runs, if any, and returns the snapshots.
func waitWarm(t *testing.T, f *Firecracker) []string {
	t.Helper()
	done := make(chan struct{})
	go func() {
		f.warm.builds.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the template snapshot is still being made")
	}
	entries, err := os.ReadDir(f.warmDir())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func called(calls []apiCall, path string) int {
	n := 0
	for _, c := range calls {
		if c.Path == path {
			n++
		}
	}
	return n
}

func warmExec(t *testing.T, f *Firecracker, id, cmd string) string {
	t.Helper()
	c, done := f.agent(id)
	defer done()
	res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: cmd})
	if err != nil {
		t.Fatalf("exec in %s: %v", id, err)
	}
	return strings.TrimSpace(res.Stdout)
}

func TestCreateRestoresTheTemplateSnapshot(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	openWarm(t, f)
	if got := waitWarm(t, f); len(got) != 1 {
		t.Fatalf("snapshots after opening: %v", got)
	}
	if f.isKnown("template-") || len(f.insts) != 0 {
		t.Fatal("the VM of the template is still there")
	}
	ctl.takeCalls()

	for _, id := range []string{"sb-one", "sb-two"} {
		inst, err := f.Create(t.Context(), Spec{ID: id, Env: map[string]string{"MINE": id}})
		if err != nil {
			t.Fatal(err)
		}
		if !inst.GuestTold {
			t.Errorf("%s: the node would send the environment again", id)
		}
		calls := ctl.takeCalls()
		if called(calls, "/snapshot/load") != 1 || called(calls, "/boot-source") != 0 {
			t.Errorf("%s was not restored: %v", id, calls)
		}
	}
	for _, id := range []string{"sb-one", "sb-two"} {
		if got := warmExec(t, f, id, "echo $MINE $SAFEPIT_SANDBOX_ID"); got != id+" "+id {
			t.Errorf("%s has the environment %q", id, got)
		}
		if b, err := diskStart(f.layout(id).hostPath("rootfs.ext4")); err != nil || !strings.HasPrefix(string(b), "CONTENT") {
			t.Errorf("%s: disk: %.20q, %v", id, b, err)
		}
	}
	for _, id := range []string{"sb-one", "sb-two"} {
		if err := f.Destroy(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if got := waitWarm(t, f); len(got) != 1 {
		t.Errorf("destroying the sandboxes left the snapshots %v", got)
	}
}

func (f *Firecracker) isKnown(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.insts {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// The spec that asks for a new size belongs to a tenant. The VM made because of
// it does not.
func TestTemplateVMKnowsNothingOfWhoAskedForIt(t *testing.T) {
	const secret = "tenant-value-1f3a"
	var mu sync.Mutex
	var template []string
	f, ctl := warmFirecracker(t, func(v *fakeVMM, r *http.Request) {
		if !strings.Contains(strings.Join(v.args, " ")+v.apiSock, "template-") {
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(b)))
		mu.Lock()
		defer mu.Unlock()
		template = append(template, r.Method+" "+r.URL.Path+" "+string(b))
	})
	openWarm(t, f)
	waitWarm(t, f)
	ctl.takeCalls()
	mu.Lock()
	template = nil
	mu.Unlock()

	spec := Spec{MemoryMiB: 1024, Env: map[string]string{"TOKEN": secret}, CACert: []byte(secret)}
	for _, id := range []string{"sb-first", "sb-second"} {
		spec.ID = id
		// The fake CA is not one, so only the boots, which don't send it, pass.
		if _, err := f.Create(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if got := waitWarm(t, f); len(got) != 2 {
		t.Fatalf("snapshots after two requests for a size: %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(template) == 0 {
		t.Fatal("the VM of the template was asked nothing: this test looks at the wrong one")
	}
	for _, r := range template {
		if !strings.HasPrefix(r, "GET /healthz ") && !strings.HasPrefix(r, "POST /v1/template/prepare ") {
			t.Errorf("the VM of the template was asked: %s", r)
		}
	}
	for _, c := range ctl.takeCalls() {
		if strings.Contains(c.Body, secret) {
			t.Errorf("%s has the environment or the CA of the sandbox: %s", c.Path, c.Body)
		}
	}
}

// The memory that is configured is not what a snapshot costs: a VM of 8 GiB has
// one like any other, from its first create on.
func TestTemplateSnapshotOfAnotherSizeIsMadeWhenAskedOnce(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	for i, spec := range []Spec{{VCPUs: 2}, {VCPUs: 4, MemoryMiB: 8192, DiskMiB: 40960}} {
		for j, restored := range []bool{false, true} {
			ctl.takeCalls()
			spec.ID = fmt.Sprintf("sb-%d-%d", i, j)
			inst, err := f.Create(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			if inst.GuestTold != restored {
				t.Errorf("%s: restored %t, want %t", spec.ID, inst.GuestTold, restored)
			}
			if got := waitWarm(t, f); len(got) != 2+i {
				t.Errorf("%s: snapshots %v, want %d", spec.ID, got, 2+i)
			}
		}
	}
}

// Whoever waits for a boot doesn't share the machine with the VM of a snapshot,
// and a size that doesn't boot has none.
func TestTemplateSnapshotIsMadeAfterTheBoot(t *testing.T) {
	var broken atomic.Bool
	f, ctl := warmFirecracker(t, nil)
	ctl.refuse = func(path string) bool { return broken.Load() && path == "/boot-source" }
	openWarm(t, f)
	waitWarm(t, f)
	broken.Store(true)
	ctl.takeCalls()
	if _, err := f.Create(t.Context(), Spec{ID: "sb-one", VCPUs: 2}); err == nil {
		t.Fatal("no error")
	}
	if got := waitWarm(t, f); len(got) != 1 {
		t.Errorf("snapshots: %v", got)
	}
	if n := called(ctl.takeCalls(), "/boot-source"); n != 1 {
		t.Errorf("%d VMs booted, want only the one of the sandbox", n)
	}
}

// The sizes are the clients' to choose. One that comes once doesn't take the
// place of a snapshot that others use.
func TestOneRequestReplacesNoTemplateSnapshot(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	create := func(id string, memMiB int) []string {
		t.Helper()
		if _, err := f.Create(t.Context(), Spec{ID: id, MemoryMiB: memMiB}); err != nil {
			t.Fatal(err)
		}
		return waitWarm(t, f)
	}
	var full []string
	for i := 1; i < maxWarm; i++ { // the default one is there
		full = create(fmt.Sprintf("sb-%d", i), 1024+2*i)
	}
	if len(full) != maxWarm {
		t.Fatalf("%d snapshots, want %d", len(full), maxWarm)
	}
	if got := create("sb-once", 4096); !slices.Equal(got, full) {
		t.Errorf("one request changed the snapshots from %v to %v", full, got)
	}
	if got := create("sb-twice", 4096); len(got) != maxWarm || slices.Equal(got, full) {
		t.Errorf("snapshots after a second request: %v, before: %v", got, full)
	}
}

// The VM of a snapshot is on top of what the node counts. On a machine without
// room for it or for its files none is started, and that is no failure of the
// template: it is made once there is room.
func TestNoTemplateSnapshotWithoutRoom(t *testing.T) {
	const gib = 1 << 30
	for name, room := range map[string]Room{
		"memory": {DiskBytes: 100 * gib, MemoryBytes: gib / 2},
		"disk":   {DiskBytes: 4 * gib, MemoryBytes: 100 * gib},
	} {
		t.Run(name, func(t *testing.T) {
			var now atomic.Pointer[Room]
			now.Store(&room)
			f, ctl := warmFirecracker(t, nil)
			f.warm.room = func() (Room, error) { return *now.Load(), nil }
			openWarm(t, f)
			waitWarm(t, f)
			spec := Spec{VCPUs: 4, MemoryMiB: 8192}
			for i := range maxWarmFailures + 1 {
				spec.ID = fmt.Sprintf("sb-%d", i)
				ctl.takeCalls()
				if _, err := f.Create(t.Context(), spec); err != nil {
					t.Fatal(err)
				}
				if got := waitWarm(t, f); len(got) != 0 {
					t.Fatalf("snapshots: %v", got)
				}
				if n := called(ctl.takeCalls(), "/boot-source"); n != 1 {
					t.Fatalf("%d VMs booted, want only the one of the sandbox", n)
				}
			}
			now.Store(&Room{DiskBytes: 100 * gib, MemoryBytes: -1}) // not known, as on a Mac
			spec.ID = "sb-room"
			if _, err := f.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			if got := waitWarm(t, f); len(got) != 1 {
				t.Errorf("snapshots once there is room: %v", got)
			}
		})
	}
}

// Every create waits for all the memory in the snapshot. One with too much of it
// is not kept, nor made again.
func TestTemplateSnapshotWithMuchMemoryInUseIsNotKept(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	f.warm.maxMemory = 1
	openWarm(t, f)
	for i := range 3 {
		if got := waitWarm(t, f); len(got) != 0 {
			t.Fatalf("snapshots: %v", got)
		}
		if _, err := f.Create(t.Context(), Spec{ID: fmt.Sprintf("sb-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	waitWarm(t, f)
	if n := called(ctl.takeCalls(), "/snapshot/create"); n != 1 {
		t.Errorf("the snapshot was made %d times, want once", n)
	}
	wantNoEntries(t, f.warmDir())
}

// A snapshot that doesn't restore costs time, not the sandbox, and the egress
// socket the node already listens on is still the one the sandbox gets.
func TestCreateBootsWhenTheSnapshotDoesNotRestore(t *testing.T) {
	var broken atomic.Bool
	f, ctl := warmFirecracker(t, nil)
	ctl.refuse = func(path string) bool { return broken.Load() && path == "/snapshot/load" }
	openWarm(t, f)
	waitWarm(t, f)
	broken.Store(true)

	ln, err := f.EgressListen("sb-one")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	inst, err := f.Create(t.Context(), Spec{ID: "sb-one"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.GuestTold {
		t.Error("a booted sandbox got no environment, and the node would not send it")
	}
	accepted := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
		accepted <- err
	}()
	c, err := net.Dial("unix", f.layout("sb-one").hostPath("v.sock_10001"))
	if err != nil {
		t.Fatalf("the egress socket is gone: %v", err)
	}
	c.Close()
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
	if got := waitWarm(t, f); len(got) != 0 {
		t.Errorf("the snapshot that doesn't restore is still used: %v", got)
	}
	if err := f.Destroy(t.Context(), "sb-one"); err != nil {
		t.Fatal(err)
	}
	left, err := filepath.Glob(filepath.Join(f.DataDir, ".egress-*"))
	if err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

// When nothing starts, the snapshot is not to blame.
func TestFailedCreateKeepsTheSnapshotAndLeavesNothing(t *testing.T) {
	var broken atomic.Bool
	f, ctl := warmFirecracker(t, nil)
	ctl.refuse = func(path string) bool {
		return broken.Load() && (path == "/snapshot/load" || path == "/boot-source")
	}
	openWarm(t, f)
	waitWarm(t, f)
	broken.Store(true)
	ln, err := f.EgressListen("sb-one")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := f.Create(t.Context(), Spec{ID: "sb-one"}); err == nil {
		t.Fatal("no error")
	}
	if got := waitWarm(t, f); len(got) != 1 {
		t.Errorf("snapshots: %v", got)
	}
	entries, err := os.ReadDir(f.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != warmDirName {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

func TestSandboxWithoutAnIdentityIsNotHandedOut(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	// The agent refuses this CA, so the copy stays locked and must not be used.
	inst, err := f.Create(t.Context(), Spec{ID: "sb-one", CACert: []byte("not a certificate")})
	if err != nil {
		t.Fatal(err)
	}
	if inst.GuestTold {
		t.Fatal("a copy of the template was handed out without an identity")
	}
	if got := warmExec(t, f, "sb-one", "echo ok"); got != "ok" {
		t.Errorf("exec: %q", got)
	}
}

func TestTemplateSnapshotsSurviveTheNode(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	openWarm(t, f)
	kept := waitWarm(t, f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	half := filepath.Join(f.warmDir(), "half.tmp")
	if err := os.MkdirAll(half, 0o700); err != nil {
		t.Fatal(err)
	}
	next := &Firecracker{Binary: f.Binary, KernelPath: f.KernelPath, TemplatesDir: f.TemplatesDir, DataDir: f.DataDir, StartVMM: ctl.start}
	t.Cleanup(func() { next.Close() })
	if err := next.sweep(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	openWarm(t, next)
	if got := waitWarm(t, next); !slices.Equal(got, kept) {
		t.Errorf("snapshots of the next node: %v, want %v", got, kept)
	}
	if calls := ctl.takeCalls(); len(calls) != 0 {
		t.Errorf("the next node made the snapshot again: %v", calls)
	}

	// Another rootfs is another snapshot, and the old one goes.
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.TemplatesDir, "base", "rootfs.ext4"), []byte("CONTENT-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	last := &Firecracker{Binary: f.Binary, KernelPath: f.KernelPath, TemplatesDir: f.TemplatesDir, DataDir: f.DataDir, StartVMM: ctl.start}
	t.Cleanup(func() { last.Close() })
	openWarm(t, last)
	if got := waitWarm(t, last); len(got) != 1 || got[0] == kept[0] {
		t.Errorf("snapshots after a new rootfs: %v, before: %v", got, kept)
	}
}

func TestRemoveWarmWhileADiskIsMade(t *testing.T) {
	for range 50 {
		dir := filepath.Join(t.TempDir(), "key")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		started, done := make(chan struct{}), make(chan struct{})
		go func() { // the disk loop, which doesn't hold warm.mu while it writes
			defer close(done)
			for i := range 100_000 {
				if os.WriteFile(filepath.Join(dir, "disk-"+strconv.Itoa(i)+".tmp"), nil, 0o600) != nil {
					return
				}
				if i == 20 {
					close(started)
				}
			}
		}()
		<-started
		err := removeWarm(dir)
		<-done
		if err != nil {
			t.Fatal(err)
		}
		if left, err := os.ReadDir(filepath.Dir(dir)); err != nil || len(left) != 0 {
			t.Fatalf("left behind: %v, %v", left, err)
		}
	}
}

func TestOldGuestAgentMeansNoTemplateSnapshots(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	var asked atomic.Int32
	ctl.guest = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/template/") {
			asked.Add(1)
			http.NotFound(w, r)
		}
	})
	openWarm(t, f)
	waitWarm(t, f)
	for _, id := range []string{"sb-a", "sb-b", "sb-c"} {
		if _, err := f.Create(t.Context(), Spec{ID: id}); err != nil {
			t.Fatal(err)
		}
		if got := waitWarm(t, f); len(got) != 0 {
			t.Fatalf("snapshots: %v", got)
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("the template was tried %d times", n)
	}
}

func TestCloseEndsTheTemplateBuild(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	building := make(chan struct{})
	var once sync.Once
	ctl.guest = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/template/") {
			_, _ = io.Copy(io.Discard, r.Body)
			once.Do(func() { close(building) })
			<-r.Context().Done()
		}
	})
	openWarm(t, f)
	select {
	case <-building:
	case <-time.After(10 * time.Second):
		t.Fatal("no template was started")
	}
	closed := make(chan error, 1)
	go func() { closed <- f.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for a build that doesn't end")
	}
	wantNoEntries(t, f.warmDir())
	if f.isKnown("template-") {
		t.Error("the VM of the template outlives the node")
	}
}

func TestTemplateSnapshotsAreLimited(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	for i := range maxWarm + 2 {
		spec := Spec{MemoryMiB: 1024 + i}
		key, err := f.warmKey(spec)
		if err != nil {
			t.Fatal(err)
		}
		f.buildWarm(key, spec)
		waitWarm(t, f)
	}
	if got := waitWarm(t, f); len(got) != maxWarm {
		t.Errorf("%d snapshots are kept, want %d", len(got), maxWarm)
	}
}

// Ten at once, some while the snapshot is being made.
func TestConcurrentCreatesWithTemplateSnapshots(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	openWarm(t, f)
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := "sb-" + string(rune('a'+i))
			if _, err := f.Create(ctx, Spec{ID: id}); err != nil {
				t.Errorf("%s: %v", id, err)
			}
		}()
	}
	wg.Wait()
	waitWarm(t, f)
	if len(f.insts) != 10 {
		t.Errorf("%d sandboxes", len(f.insts))
	}
}

// A machine that lost power can leave a snapshot whose name is on the disk and
// whose files are not, or not whole. The next node makes it again.
func TestDamagedTemplateSnapshotIsMadeAgain(t *testing.T) {
	cut := func(name string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			p := filepath.Join(dir, name)
			st, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := cmp.Or(os.Chmod(p, 0o600), os.Truncate(p, st.Size()/2)); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(name string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, damage := range map[string]func(t *testing.T, dir string){
		"state cut":      cut("snap.state"),
		"memory cut":     cut("snap.mem"),
		"disk cut":       cut("rootfs.ext4"),
		"state missing":  remove("snap.state"),
		"memory missing": remove("snap.mem"),
		"disk missing":   remove("rootfs.ext4"),
		"empty": func(t *testing.T, dir string) {
			if err := cmp.Or(os.RemoveAll(dir), os.Mkdir(dir, 0o700)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := warmFirecracker(t, nil)
			f.warm.pause = time.Hour
			openWarm(t, f)
			kept := waitWarm(t, f)
			if len(kept) != 1 {
				t.Fatalf("snapshots: %v", kept)
			}
			f.closeWarm()
			damage(t, filepath.Join(f.warmDir(), kept[0]))

			f.warm = fcWarm{pause: time.Hour}
			ctl.takeCalls()
			openWarm(t, f)
			if got := waitWarm(t, f); !slices.Equal(got, kept) {
				t.Errorf("snapshots: %v, want %v", got, kept)
			}
			if n := called(ctl.takeCalls(), "/snapshot/create"); n != 1 {
				t.Fatalf("the snapshot was made %d times after the damage, want once", n)
			}
			inst, err := f.Create(t.Context(), Spec{ID: "sb-after"})
			if err != nil {
				t.Fatal(err)
			}
			if !inst.GuestTold {
				t.Error("the sandbox booted, it was not restored from the new snapshot")
			}
		})
	}
}

package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

var _ runtime.Hibernator = (*moveRuntime)(nil)

// moveRuntime hibernates as Firecracker does on a disk store beside its VMs:
// the snapshot is the VM's own memory file and disk, linked into the store,
// and a wake runs the guest on the disk of the snapshot. The VMs' files are in
// dir, which a crash takes away with the VMs.
type moveRuntime struct {
	*hookRuntime
	dir string
	// at, when set, is called between two of its steps.
	at func(step string)
	// memory is what the guest has in memory when it hibernates.
	memory string
	// wakeErr is the error of a wake that got as far as running the guest.
	wakeErr error
	wakes   atomic.Int64

	mu      sync.Mutex
	stopped map[string]bool // hibernated: the VMM is gone
}

func newMoveRuntime(t testing.TB) *moveRuntime {
	t.Helper()
	return &moveRuntime{
		hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}},
		dir:         t.TempDir(),
		stopped:     map[string]bool{},
	}
}

func (r *moveRuntime) file(id, name string) string { return filepath.Join(r.dir, id, name) }

func (r *moveRuntime) step(s string) {
	if r.at != nil {
		r.at(s)
	}
}

// writeDisk is the guest of id writing to its disk.
func (r *moveRuntime) writeDisk(t testing.TB, id, s string) {
	t.Helper()
	if err := os.WriteFile(r.file(id, "disk"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *moveRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	in, err := r.hookRuntime.Create(ctx, spec)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(r.file(spec.ID, "disk")), 0o700)
	}
	if err == nil {
		err = os.WriteFile(r.file(spec.ID, "disk"), []byte("new"), 0o600)
	}
	return in, err
}

func (r *moveRuntime) Resume(ctx context.Context, id string) error {
	r.mu.Lock()
	stopped := r.stopped[id]
	r.mu.Unlock()
	if stopped {
		return errors.New("the VMM ended with the hibernation")
	}
	return r.hookRuntime.Resume(ctx, id)
}

func (r *moveRuntime) Hibernate(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	lk, ok := store.(snapshot.Linker)
	if !ok {
		return nil, errors.New("not a store on this disk")
	}
	if err := os.WriteFile(r.file(id, "mem"), []byte(r.memory), 0o600); err != nil {
		return nil, err
	}
	r.step("memory written")
	m := &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Parts: map[string]string{"mem": prefix + "mem.bin", "disk": prefix + "disk"}}
	for _, part := range []string{"mem", "disk"} {
		if err := lk.Link(m.Parts[part], r.file(id, part)); err != nil {
			return nil, err
		}
		r.step("handed over " + part)
	}
	if err := snapshot.PutManifest(ctx, store, prefix, m); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.stopped[id] = true
	r.mu.Unlock()
	r.step("VMM gone")
	return m, nil
}

func (r *moveRuntime) Wake(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	r.wakes.Add(1)
	blob, err := store.(snapshot.Linker).LocalPath(m.Parts["disk"])
	if err != nil {
		return nil, err
	}
	disk := r.file(spec.ID, "disk")
	if err := os.MkdirAll(filepath.Dir(disk), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(disk)
	if err := os.Link(blob, disk); err != nil {
		return nil, err
	}
	r.step("disk taken")
	in, err := r.hookRuntime.Restore(ctx, spec, store, m)
	if err == nil && r.wakeErr != nil {
		_ = r.hookRuntime.Destroy(ctx, spec.ID)
		err = r.wakeErr
	}
	if err != nil {
		_ = os.RemoveAll(filepath.Dir(disk))
		return nil, err
	}
	r.mu.Lock()
	delete(r.stopped, spec.ID)
	r.mu.Unlock()
	// The guest runs, on the disk of the snapshot.
	old, err := os.ReadFile(disk)
	if err == nil {
		err = os.WriteFile(disk, append(old, " and ran"...), 0o600)
	}
	return in, err
}

func (r *moveRuntime) Destroy(ctx context.Context, id string) error {
	if err := r.hookRuntime.Destroy(ctx, id); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.stopped, id)
	r.mu.Unlock()
	return os.RemoveAll(filepath.Dir(r.file(id, "disk")))
}

func (d hostDisk) startMove(t *testing.T, cfg Config) (*Node, *moveRuntime) {
	t.Helper()
	rt := newMoveRuntime(t)
	n, _ := d.startOn(t, cfg, rt, rt.hookRuntime)
	return n, rt
}

func newMoveNode(t testing.TB, cfg Config) (*Node, *moveRuntime) {
	t.Helper()
	rt := newMoveRuntime(t)
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.ID, cfg.Runtime, cfg.Snapshots = "n1", rt, disk
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	n := New(cfg)
	t.Cleanup(func() {
		rt.onDestroy = nil
		n.Close()
	})
	return n, rt
}

// A crash between any two steps, with a runtime that gives the store the VM's
// own files and takes them back, leaves the memory and the disk of the last
// hibernation, or nothing: never a disk that the guest wrote after the memory.
func TestCrashBetweenAnyTwoStepsMovingFiles(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	store := &deleteHookStore{Disk: disk}
	n, rt := d.startMove(t, Config{Snapshots: store})

	type crash struct {
		at   string
		disk hostDisk
	}
	var crashes []crash
	phase := ""
	at := func(step string) { crashes = append(crashes, crash{phase + ": " + step, d.crashed(t)}) }
	n.records.atStep, rt.at = at, at
	rt.onDestroy = func(context.Context, string) error { at("before the VM goes"); return nil }
	var restoreErr error
	rt.onRestore = func(context.Context, string) error { at("before the VM is back"); return restoreErr }
	store.onDelete = func(key string) { at("before deleting " + filepath.Base(key)) }
	ctx := context.Background()

	createWithSecrets(t, n, "sb1")
	phase, rt.memory = "first hibernation", "first"
	rt.writeDisk(t, "sb1", "disk of first")
	hibernate(t, n, "sb1")
	at("done")
	phase, restoreErr = "failed resume", errors.New("no")
	if _, err := n.Resume(ctx, "sb1"); err == nil {
		t.Fatal("resume succeeded")
	}
	at("done")
	phase, restoreErr = "resume", nil
	rt.onDial = func(string) { rt.onDial = nil; at("VM back") }
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	at("done")
	phase, rt.memory = "second hibernation", "second"
	rt.writeDisk(t, "sb1", "disk of second")
	hibernate(t, n, "sb1")
	at("done")
	phase = "destroy"
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	at("done")

	// The memory that the next process finds; "" is nothing.
	want := map[string]string{}
	for _, h := range []string{"first", "second"} {
		for _, step := range []string{"marked", "memory written", "handed over mem", "handed over disk", "VMM gone",
			"snapshot on disk", "record not written", "record in a temporary file"} {
			want[h+" hibernation: "+step] = ""
		}
		for _, step := range []string{"record written, mark still there", "before the VM goes", "done"} {
			want[h+" hibernation: "+step] = h
		}
	}
	for step, mem := range map[string]string{
		"failed resume: disk taken":              "",
		"failed resume: before the VM is back":   "",
		"failed resume: before the VM goes":      "first",
		"failed resume: done":                    "first",
		"resume: disk taken":                     "",
		"resume: before the VM is back":          "",
		"resume: VM back":                        "",
		"resume: done":                           "",
		"destroy: before deleting disk":          "",
		"destroy: before deleting manifest.json": "",
		"destroy: before deleting mem.bin":       "",
		"destroy: done":                          "",
	} {
		want[step] = mem
	}
	for _, c := range crashes {
		mem, ok := want[c.at]
		if !ok {
			t.Errorf("a step the test does not know: %s", c.at)
			continue
		}
		delete(want, c.at)
		t.Run(c.at, func(t *testing.T) {
			n, rt := c.disk.startMove(t, Config{})
			if mem == "" {
				if got := heldIDs(t, n); len(got) != 0 {
					t.Fatalf("held: %v, want nothing", got)
				}
				if got := c.disk.files(t); len(got) != 0 {
					t.Fatalf("left on disk: %v", got)
				}
				return
			}
			var gotMem, gotDisk []byte
			rt.onRestore = func(ctx context.Context, id string) (err error) {
				dir := filepath.Join(c.disk.snaps, "sandboxes", id, "hibernate")
				if gotMem, err = os.ReadFile(filepath.Join(dir, "mem.bin")); err == nil {
					gotDisk, err = os.ReadFile(filepath.Join(dir, "disk"))
				}
				return err
			}
			checkResumes(t, n, rt.hookRuntime, "sb1", testPolicy)
			if string(gotMem) != mem || string(gotDisk) != "disk of "+mem {
				t.Fatalf("resumed with the memory %q and the disk %q, want those of %q", gotMem, gotDisk, mem)
			}
			if err := n.Destroy(context.Background(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if got := c.disk.files(t); len(got) != 0 {
				t.Fatalf("left on disk after a destroy: %v", got)
			}
		})
	}
	for step := range want {
		t.Errorf("no crash at %s", step)
	}
}

// A wake that failed after the guest may have run on the snapshot's disk does
// not put the record back: a later wake would pair the memory of the snapshot
// with a newer disk. The sandbox is lost instead.
func TestWakeAfterTheGuestRanIsNotUndone(t *testing.T) {
	d := newHostDisk(t)
	n, rt := d.startMove(t, Config{})
	ctx := context.Background()
	createWithSecrets(t, n, "sb1")
	rt.memory = "first"
	hibernate(t, n, "sb1")
	rt.wakeErr = fmt.Errorf("%w: the guest did not answer", runtime.ErrSnapshotUsed)
	if _, err := n.Resume(ctx, "sb1"); err == nil {
		t.Fatal("resumed")
	}
	if _, err := os.Stat(d.record("sb1")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the record is back: %v", err)
	}
	if s, err := n.Get("sb1"); err == nil && s.State == proto.StateHibernated {
		t.Fatal("still hibernated")
	}
	n.reap(ctx)
	if got := d.files(t); len(got) != 0 {
		t.Fatalf("left on disk: %v", got)
	}
	if n2, _ := d.crashed(t).startMove(t, Config{}); len(heldIDs(t, n2)) != 0 {
		t.Fatal("the next process holds the sandbox")
	}
}

// syncFailStore fails to sync while fail is set: the record can't be written.
type syncFailStore struct {
	*snapshot.Disk
	fail atomic.Bool
}

func (s *syncFailStore) Sync(ctx context.Context, keys []string) error {
	if s.fail.Load() {
		return errors.New("disk error")
	}
	return s.Disk.Sync(ctx, keys)
}

// When the record of a hibernation can't be written, the sandbox stays paused
// with its snapshot, but its VMM is gone: a request wakes it from the snapshot.
func TestUnrecordedHibernationWakesFromItsSnapshot(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	st := &syncFailStore{Disk: disk}
	st.fail.Store(true)
	n, rt := d.startMove(t, Config{Snapshots: st})
	ctx := context.Background()
	createWithSecrets(t, n, "sb1")
	rt.memory = "first"
	rt.writeDisk(t, "sb1", "disk of first")
	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	n.reap(ctx)
	if s, _ := n.Get("sb1"); s == nil || s.State != proto.StatePaused {
		t.Fatalf("after a hibernation without a record: %+v", s)
	}
	st.fail.Store(false)
	var gotDisk []byte
	rt.onRestore = func(ctx context.Context, id string) (err error) {
		gotDisk, err = os.ReadFile(filepath.Join(d.snaps, "sandboxes", id, "hibernate", "disk"))
		return err
	}
	if s, err := n.Resume(ctx, "sb1"); err != nil || s.State != proto.StateRunning {
		t.Fatalf("resume: %+v (%v)", s, err)
	}
	if rt.wakes.Load() != 1 || string(gotDisk) != "disk of first" {
		t.Fatalf("%d wakes, with the disk %q", rt.wakes.Load(), gotDisk)
	}
}

// A hibernation that takes long, as one that copies a large disk to another
// file system, does not keep the reaper from the other sandboxes.
func TestLongHibernationDoesNotHoldUpTheReaper(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond, TickInterval: time.Millisecond})
	ctx := context.Background()
	mustCreate(t, n, "sb1")
	mustCreate(t, n, "sb2")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rt.onSnapshot = func(ctx context.Context, id, prefix string) error {
		if id == "sb1" {
			once.Do(func() { close(started) })
			<-release
		}
		return nil
	}
	runCtx, stop := context.WithCancel(ctx)
	ran := make(chan struct{})
	go func() { n.Run(runCtx); close(ran) }()
	t.Cleanup(func() { stop(); <-ran })
	t.Cleanup(func() { close(release) })
	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("sb1 does not hibernate")
	}
	if _, err := n.Pause(ctx, "sb2"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if s, _ := n.Get("sb2"); s != nil && s.State == proto.StateHibernated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sb2 waits for the hibernation of sb1")
		}
	}
}

// The reaper works on a few sandboxes at once, never on more: each hibernation
// may write a whole disk.
func TestReaperWorksOnAFewSandboxesAtOnce(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	ctx := context.Background()
	for i := range reapParallel + 2 {
		id := fmt.Sprintf("sb%d", i)
		mustCreate(t, n, id)
		if _, err := n.Pause(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	var now, most atomic.Int64
	release := make(chan struct{})
	rt.onSnapshot = func(ctx context.Context, id, prefix string) error {
		c := now.Add(1)
		for m := most.Load(); c > m && !most.CompareAndSwap(m, c); m = most.Load() {
		}
		<-release
		now.Add(-1)
		return nil
	}
	reaped := make(chan struct{})
	go func() { n.reap(ctx); close(reaped) }()
	for deadline := time.Now().Add(10 * time.Second); now.Load() < reapParallel; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			got := now.Load()
			close(release)
			<-reaped
			t.Fatalf("%d hibernations at once, want %d", got, reapParallel)
		}
	}
	time.Sleep(20 * time.Millisecond) // for one too many to show
	close(release)
	<-reaped
	if m := most.Load(); m != reapParallel {
		t.Errorf("at most %d hibernations at once, want %d", m, reapParallel)
	}
	for i := range reapParallel + 2 {
		if s, _ := n.Get(fmt.Sprintf("sb%d", i)); s == nil || s.State != proto.StateHibernated {
			t.Errorf("sb%d: %+v", i, s)
		}
	}
}

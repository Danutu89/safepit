package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// keptMachine is what outlives the process of a node: the VMs that its runtime
// started, until something destroys them.
type keptMachine struct {
	mu   sync.Mutex
	boot string
	next int
	vms  map[int]*keptVM
}

type keptVM struct {
	id     string
	guest  *fakeGuest
	paused bool
	owner  *keptRuntime // the process that has it
	spared *keptRuntime // the process that leaves it alone
}

func newKeptMachine(t testing.TB) *keptMachine {
	m := &keptMachine{boot: "boot-1", vms: map[int]*keptVM{}}
	t.Cleanup(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, vm := range m.vms {
			vm.guest.Close()
		}
	})
	return m
}

// alive lists the VMs that run, by id.
func (m *keptMachine) alive() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for _, vm := range m.vms {
		ids = append(ids, vm.id)
	}
	return ids
}

// keptRuntime is a runtime.Keeper on a keptMachine.
type keptRuntime struct {
	*hookRuntime
	m *keptMachine
	// refuse, when set, fails the adoption of these sandboxes; keepErr fails
	// every Keep.
	refuse  map[string]bool
	keepErr error
	// onAdopt, when set, is called at the start of each adoption.
	onAdopt func(ctx context.Context, id string) error
	// Called once the runtime did it, before the node knows.
	afterPause, afterRestore, afterHibernate func(id string)

	// memory, when set, is closed once the memory of a restored sandbox is
	// there. restored has the specs of all of them.
	memory   chan struct{}
	restored []runtime.Spec
	onWait   func(ctx context.Context) // when somebody starts to wait for memory

	spared map[string]int // PIDs by sandbox, see Spare

	stateMu        sync.Mutex
	killed, closed bool

	host runtime.MoveHost // move_test.go
	cpu  string

	settled atomic.Int32 // handover_test.go
	movable func(id string) error
	owns    atomic.Bool
}

func (r *keptRuntime) MemoryPending(id string) bool {
	if r.memory == nil {
		return false
	}
	select {
	case <-r.memory:
		return false
	default:
		return true
	}
}

func (r *keptRuntime) WaitMemory(ctx context.Context, id string) error {
	if r.memory == nil {
		return nil
	}
	if r.onWait != nil {
		r.onWait(ctx)
	}
	select {
	case <-r.memory:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *keptRuntime) find(id string) (int, *keptVM) {
	for pid, vm := range r.m.vms {
		if vm.id == id && vm.owner == r {
			return pid, vm
		}
	}
	return 0, nil
}

func (r *keptRuntime) started(id string) {
	r.bindRuntime.mu.Lock()
	g := r.bindRuntime.guests[id]
	r.bindRuntime.mu.Unlock()
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	r.m.next++
	r.m.vms[r.m.next] = &keptVM{id: id, guest: g, owner: r}
}

func (r *keptRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	in, err := r.hookRuntime.Create(ctx, spec)
	if err == nil {
		r.started(spec.ID)
	}
	return in, err
}

func (r *keptRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	r.stateMu.Lock()
	r.restored = append(r.restored, spec)
	r.stateMu.Unlock()
	in, err := r.hookRuntime.Restore(ctx, spec, store, m)
	if err == nil {
		r.started(spec.ID)
		if r.afterRestore != nil {
			r.afterRestore(spec.ID)
		}
	}
	return in, err
}

// Hibernate ends the VM once its snapshot is written, as Firecracker does.
func (r *keptRuntime) Hibernate(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	m, err := r.hookRuntime.Snapshot(ctx, id, store, prefix)
	if err != nil {
		return nil, err
	}
	r.m.mu.Lock()
	if pid, vm := r.find(id); vm != nil {
		vm.guest.Close()
		delete(r.m.vms, pid)
	}
	r.m.mu.Unlock()
	if r.afterHibernate != nil {
		r.afterHibernate(id)
	}
	return m, nil
}

func (r *keptRuntime) Wake(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	return r.Restore(ctx, spec, store, m)
}

func (r *keptRuntime) setPaused(id string, paused bool) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if _, vm := r.find(id); vm != nil {
		vm.paused = paused
	}
}

func (r *keptRuntime) Pause(ctx context.Context, id string) error {
	err := r.hookRuntime.Pause(ctx, id)
	if err == nil {
		r.setPaused(id, true)
		if r.afterPause != nil {
			r.afterPause(id)
		}
	}
	return err
}

func (r *keptRuntime) Resume(ctx context.Context, id string) error {
	err := r.hookRuntime.Resume(ctx, id)
	if err == nil {
		r.setPaused(id, false)
	}
	return err
}

func (r *keptRuntime) Destroy(ctx context.Context, id string) error {
	if r.onDestroy != nil {
		if err := r.onDestroy(ctx, id); err != nil {
			return err
		}
	}
	if r.dead() {
		return nil // a killed process does nothing more
	}
	r.set(id, false)
	r.cpus.ended(id)
	if err := r.bindRuntime.Destroy(ctx, id); err != nil {
		return err
	}
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if pid, vm := r.find(id); vm != nil {
		delete(r.m.vms, pid)
	}
	if pid, ok := r.spared[id]; ok {
		r.m.vms[pid].guest.Close()
		delete(r.m.vms, pid)
		delete(r.spared, id)
	}
	return nil
}

// Spare finds the VM by its record, or else by its name.
func (r *keptRuntime) Spare(id string, k *runtime.Kept, names ...string) bool {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	for pid, vm := range r.m.vms {
		if vm.owner != nil && !vm.owner.gone() || k == nil && !slices.Contains(names, vm.id) ||
			k != nil && (k.PID != pid || k.BootID != r.m.boot) {
			continue
		}
		vm.spared = r
		if r.spared == nil {
			r.spared = map[string]int{}
		}
		r.spared[id] = pid
		return true
	}
	return false
}

func (r *keptRuntime) Keep(id string) (*runtime.Kept, error) {
	if r.keepErr != nil {
		return nil, r.keepErr
	}
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	pid, vm := r.find(id)
	if vm == nil {
		return nil, runtime.ErrNotFound
	}
	if r.MemoryPending(id) {
		return nil, runtime.ErrNotKept
	}
	return &runtime.Kept{BootID: r.m.boot, PID: pid, ExecName: "fake"}, nil
}

func (r *keptRuntime) Adopt(ctx context.Context, spec runtime.Spec, k *runtime.Kept) (bool, error) {
	if r.refuse[spec.ID] {
		return false, errors.New("refused by the test")
	}
	if r.onAdopt != nil {
		if err := r.onAdopt(ctx, spec.ID); err != nil {
			return false, err
		}
	}
	r.m.mu.Lock()
	vm := r.m.vms[k.PID]
	if k.BootID != r.m.boot || vm == nil || vm.id != spec.ID || vm.owner == r {
		r.m.mu.Unlock()
		return false, errors.New("no such VM")
	}
	vm.owner = r
	paused := vm.paused
	r.m.mu.Unlock()
	r.bindRuntime.mu.Lock()
	r.bindRuntime.specs[spec.ID] = spec
	r.bindRuntime.guests[spec.ID] = vm.guest
	r.bindRuntime.mu.Unlock()
	r.set(spec.ID, true)
	return paused, nil
}

func (r *keptRuntime) Release(id string) {
	r.bindRuntime.mu.Lock()
	delete(r.bindRuntime.guests, id)
	r.bindRuntime.mu.Unlock()
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if _, vm := r.find(id); vm != nil {
		vm.owner = nil
	}
}

// SweepLeftovers destroys the VMs that no running process has.
func (r *keptRuntime) SweepLeftovers() error {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	for pid, vm := range r.m.vms {
		if (vm.owner == nil || vm.owner.dead()) && vm.spared != r {
			vm.guest.Close()
			delete(r.m.vms, pid)
		}
	}
	return nil
}

// dead: its node was killed.
func (r *keptRuntime) dead() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.killed
}

// gone: its node was killed or stopped.
func (r *keptRuntime) gone() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.killed || r.closed
}

var (
	_ runtime.Keeper       = (*keptRuntime)(nil)
	_ runtime.Hibernator   = (*keptRuntime)(nil)
	_ runtime.MemoryLoader = (*keptRuntime)(nil)
)

// keptNode is a node on d whose VMs run on m.
type keptNode struct {
	*Node
	rt   *keptRuntime
	log  *bytes.Buffer
	disk hostDisk
}

// Close is a clean stop of the node.
func (k keptNode) Close() error {
	k.rt.stateMu.Lock()
	k.rt.closed = true
	k.rt.stateMu.Unlock()
	return k.Node.Close()
}

func startKept(t testing.TB, d hostDisk, m *keptMachine, change ...func(*keptRuntime)) keptNode {
	t.Helper()
	rt := &keptRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}, m: m}
	for _, c := range change {
		c(rt)
	}
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	n := New(Config{ID: "n1", Runtime: rt, Snapshots: disk, StateDir: d.state, EgressHostAccess: true,
		HibernateAfter: time.Nanosecond, Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: &log}, nil))})
	t.Cleanup(func() {
		rt.onDestroy = nil
		rt.stateMu.Lock()
		done := rt.killed || rt.closed
		rt.stateMu.Unlock()
		if !done {
			n.Close()
		}
	})
	return keptNode{n, rt, &log, d}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// kill is a kill -9 of the node: the next process finds d as it is now.
func (k keptNode) kill(t *testing.T) hostDisk {
	t.Helper()
	c := k.disk.crashed(t)
	k.rt.stateMu.Lock()
	k.rt.killed = true
	k.rt.stateMu.Unlock()
	return c
}

func (k keptNode) entry(t *testing.T, id string) *entry {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	e := k.sbx[id]
	if e == nil {
		t.Fatalf("the node has no %s", id)
	}
	return e
}

func runIn(t *testing.T, e *entry, shell string) string {
	t.Helper()
	r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: shell, Cwd: "/"})
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("%q: %+v %v", shell, r, err)
	}
	return r.Stdout
}

func TestRunningSandboxesOutliveTheirNode(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "upstream")
	}))
	defer up.Close()
	for _, how := range []string{"Close", "kill -9"} {
		t.Run(how, func(t *testing.T) {
			d, m := newHostDisk(t), newKeptMachine(t)
			first := startKept(t, d, m)
			policy := proto.EgressPolicy{AllowDomains: []string{"127.0.0.1", "api.example.com"}, BlockPrivate: new(bool),
				InterceptTLS: true, Credentials: testPolicy.Credentials}
			if _, err := first.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Env: map[string]string{"API_KEY": testEnvSecret},
				Egress: &policy, IdleLimits: proto.IdleLimits{IdleDeleteSec: 3600}}); err != nil {
				t.Fatal(err)
			}
			mustCreate(t, first.Node, "sb2")
			if _, err := first.Pause(t.Context(), "sb2"); err != nil {
				t.Fatal(err)
			}
			e := first.entry(t, "sb1")
			runIn(t, e, "echo kept > note")
			ca := string(e.proxy.CACertPEM())
			if resp, err := unixProxyClient(t, strings.TrimPrefix(e.egressAddr, "unix:")).Get(up.URL); err != nil {
				t.Fatal(err)
			} else {
				resp.Body.Close()
			}
			before, _ := first.Get("sb1")

			next := d
			if how == "Close" {
				if err := first.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				next = first.kill(t)
			}
			if len(m.alive()) != 2 {
				t.Fatalf("the VMs that run after the node: %v", m.alive())
			}
			for _, secret := range []string{testEnvSecret, testCredSecret, "PRIVATE KEY"} {
				filepath.WalkDir(next.state, func(p string, de fs.DirEntry, err error) error {
					if b, _ := os.ReadFile(p); err == nil && !de.IsDir() && bytes.Contains(b, []byte(secret)) {
						t.Errorf("%s holds %q in clear", p, secret)
					}
					return nil
				})
			}

			second := startKept(t, next, m)
			if got := second.held(); got == nil || strings.Join(*got, ",") != "sb1,sb2" {
				t.Fatalf("the restarted node holds %v; log: %s", got, second.log)
			}
			if s, err := second.Get("sb2"); err != nil || s.State != proto.StatePaused {
				t.Fatalf("sb2: %+v %v", s, err)
			}
			s, err := second.Get("sb1")
			if err != nil || s.State != proto.StateRunning {
				t.Fatalf("sb1: %+v %v", s, err)
			}
			if how == "Close" && s.EgressBytesIn != before.EgressBytesIn {
				t.Errorf("egress counted %d bytes, %d before", s.EgressBytesIn, before.EgressBytesIn)
			}
			e = second.entry(t, "sb1")
			if got := runIn(t, e, "cat note"); got != "kept\n" {
				t.Errorf("the sandbox lost its files: %q", got)
			}
			if string(e.proxy.CACertPEM()) != ca {
				t.Error("the adopted sandbox has another CA")
			}
			if e.idle.IdleDeleteSec != 3600 || e.spec.Env["API_KEY"] != testEnvSecret {
				t.Errorf("the record lost the limits or the env: %+v %v", e.idle, e.spec.Env)
			}
			c := unixProxyClient(t, strings.TrimPrefix(e.egressAddr, "unix:"))
			resp, err := c.Get(up.URL)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) != "upstream" {
				t.Errorf("egress after the restart: %d %q", resp.StatusCode, b)
			}
			resp, err = c.Get("http://refused.example.com/")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("the policy lets through what it refused: %d", resp.StatusCode)
			}
			if _, err := second.Resume(t.Context(), "sb2"); err != nil {
				t.Fatal(err)
			}
			if err := second.Destroy(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(next.state, "running", "sb1.rec")); !os.IsNotExist(err) {
				t.Errorf("the record of a destroyed sandbox is left: %v", err)
			}
			if got := m.alive(); len(got) != 1 || got[0] != "sb2" {
				t.Errorf("VMs after the destroy: %v", got)
			}
		})
	}
}

// A VMM that does not answer costs its own sandbox, not the ones after it.
func TestHungVMCostsOnlyItsOwnSandbox(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	const healthy = 10
	mustCreate(t, first.Node, "sb00") // the first one that the next node asks
	for i := range healthy {
		mustCreate(t, first.Node, fmt.Sprintf("sb%02d", i+1))
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	var answered atomic.Int32
	others := make(chan struct{})
	second := startKept(t, d, m, func(r *keptRuntime) {
		r.onAdopt = func(ctx context.Context, id string) error {
			if id != "sb00" {
				if err := ctx.Err(); err != nil {
					return err
				}
				if answered.Add(1) == healthy {
					close(others)
				}
				return nil
			}
			// Hangs until the others had their turn, or until its time is over.
			select {
			case <-others:
				return errors.New("no answer")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	if got := second.held(); got == nil || len(*got) != healthy || slices.Contains(*got, "sb00") {
		t.Errorf("of %d healthy sandboxes the restarted node holds %v; log: %s", healthy, got, second.log)
	}
	if got := len(m.alive()); got != healthy {
		t.Errorf("%d VMs still run, want %d", got, healthy)
	}
	if log := second.log.String(); strings.Count(log, "sandbox lost") != 1 || !strings.Contains(log, "sandbox=sb00") {
		t.Errorf("log: %s", log)
	}
	if ids, err := second.records.listRunning(); err != nil || len(ids) != healthy {
		t.Errorf("records left: %v %v", ids, err)
	}
	runIn(t, second.entry(t, "sb10"), "true")
}

// Adoptions run a bounded number at a time, and each one has its own time: one
// that waited for its turn has not used any of it.
func TestAdoptionsAreBoundedAndTimedOneByOne(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	const count = adoptParallel + 3
	for i := range count {
		mustCreate(t, first.Node, fmt.Sprintf("sb%03d", i))
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	var (
		mu        sync.Mutex
		now, most int
		ctxs      []context.Context
		full      = make(chan struct{})
	)
	second := startKept(t, d, m, func(r *keptRuntime) {
		r.onAdopt = func(ctx context.Context, id string) error {
			mu.Lock()
			now++
			most = max(most, now)
			if len(ctxs) >= adoptParallel && !slices.ContainsFunc(ctxs, func(c context.Context) bool { return c.Err() != nil }) {
				t.Errorf("%s began while the time of every adoption before it still ran", id)
			}
			ctxs = append(ctxs, ctx)
			if len(ctxs) == adoptParallel {
				close(full)
			}
			mu.Unlock()
			defer func() { mu.Lock(); now--; mu.Unlock() }()
			select {
			case <-full: // the first ones wait for each other
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	if second.Count() != count {
		t.Errorf("%d of %d sandboxes are back; log: %s", second.Count(), count, second.log)
	}
	if most != adoptParallel {
		t.Errorf("at most %d adoptions at once, want %d", most, adoptParallel)
	}
}

// The start of a node after one that left 100 sandboxes running, each of which
// takes 50 ms to answer.
func BenchmarkAdoptRunning(b *testing.B) {
	d, m := newHostDisk(b), newKeptMachine(b)
	n := startKept(b, d, m)
	const count = 100
	for i := range count {
		mustCreate(b, n.Node, fmt.Sprintf("sb%03d", i))
	}
	for b.Loop() {
		b.StopTimer()
		if err := n.Close(); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		n = startKept(b, d, m, func(r *keptRuntime) {
			r.onAdopt = func(ctx context.Context, id string) error {
				select {
				case <-time.After(50 * time.Millisecond):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		})
		if n.Count() != count {
			b.Fatalf("%d of %d sandboxes are back", n.Count(), count)
		}
	}
}

// A node killed in the middle of a change leaves either a VM without a record,
// which the next one removes, or a record of a VM that is still the same.
func TestKilledNodeLeavesNothingHalfAdopted(t *testing.T) {
	for _, c := range []struct {
		name string
		// at sets up first so that it calls crash at the moment of the kill,
		// and then makes it get there.
		at      func(t *testing.T, first keptNode, crash func())
		running []string // what the next node holds
		state   string   // of sb1, when it holds it
	}{
		{"create", func(t *testing.T, first keptNode, crash func()) {
			// Once the VM starts, before its record.
			first.rt.bindRuntime.prepare = func(string) { crash() }
			mustCreate(t, first.Node, "sb1")
		}, nil, ""},
		{"destroy", func(t *testing.T, first keptNode, crash func()) {
			mustCreate(t, first.Node, "sb1")
			first.rt.onDestroy = func(context.Context, string) error { crash(); return nil }
			if err := first.Destroy(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
		}, nil, ""},
		{"fork", func(t *testing.T, first keptNode, crash func()) {
			mustCreate(t, first.Node, "sb1")
			first.rt.afterRestore = func(string) { crash() }
			if _, err := first.Fork(t.Context(), "sb1", "sb9"); err != nil {
				t.Fatal(err)
			}
		}, []string{"sb1"}, proto.StateRunning},
		{"pause", func(t *testing.T, first keptNode, crash func()) {
			mustCreate(t, first.Node, "sb1")
			first.rt.afterPause = func(string) { crash() }
			if _, err := first.Pause(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
		}, []string{"sb1"}, proto.StatePaused},
		{"hibernation done but for the destroy", func(t *testing.T, first keptNode, crash func()) {
			mustCreate(t, first.Node, "sb1")
			first.rt.onDestroy = func(context.Context, string) error { crash(); return nil }
			hibernate(t, first.Node, "sb1")
		}, []string{"sb1"}, proto.StateHibernated},
		{"hibernation with its VM ended, before its record", func(t *testing.T, first keptNode, crash func()) {
			// Its running record is still there, for a VMM that is gone.
			mustCreate(t, first.Node, "sb1")
			first.rt.afterHibernate = func(string) { crash() }
			hibernate(t, first.Node, "sb1")
		}, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, m := newHostDisk(t), newKeptMachine(t)
			first := startKept(t, d, m)
			var once sync.Once
			var next hostDisk
			c.at(t, first, func() { once.Do(func() { next = first.kill(t) }) })
			if next.state == "" {
				t.Fatal("the kill never came")
			}
			second := startKept(t, next, m)
			got := second.held()
			if got == nil || strings.Join(*got, ",") != strings.Join(c.running, ",") {
				t.Fatalf("the next node holds %v, want %v; log: %s", got, c.running, second.log)
			}
			if c.state != "" {
				if s, err := second.Get("sb1"); err != nil || s.State != c.state {
					t.Fatalf("sb1: %+v %v", s, err)
				}
			} else if s, err := second.Get("sb1"); err == nil {
				t.Errorf("the next node has sb1: %+v", s)
			}
			// Nothing runs that the node doesn't have.
			for _, id := range m.alive() {
				if s, err := second.Get(id); err != nil || s.State == proto.StateHibernated {
					t.Errorf("%s runs for nobody: %+v %v", id, s, err)
				}
			}
			if c.state == proto.StateHibernated {
				if _, err := os.Stat(filepath.Join(next.state, "running", "sb1.rec")); !os.IsNotExist(err) {
					t.Errorf("a hibernated sandbox keeps its running record: %v", err)
				}
			}
		})
	}
}

// The policy of an adopted sandbox is never wider than the last one it had.
func TestAdoptedSandboxHasItsLastPolicy(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	wide := proto.EgressPolicy{AllowDomains: []string{"*"}}
	if _, err := first.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Egress: &wide}); err != nil {
		t.Fatal(err)
	}
	narrow := proto.EgressPolicy{AllowDomains: []string{"api.example.com"}}
	if err := first.SetEgress("sb1", narrow); err != nil {
		t.Fatal(err)
	}
	second := startKept(t, first.kill(t), m)
	if got := second.entry(t, "sb1").proxy.Policy(); strings.Join(got.AllowDomains, ",") != "api.example.com" {
		t.Fatalf("adopted with %v", got.AllowDomains)
	}

	// A record that can't be rewritten goes: the VM is lost, not wider.
	if err := second.SetEgress("sb1", wide); err != nil {
		t.Fatal(err)
	}
	second.rt.keepErr = errors.New("no room on the disk")
	if err := second.SetEgress("sb1", narrow); err != nil {
		t.Fatal(err)
	}
	if got := second.entry(t, "sb1").proxy.Policy(); strings.Join(got.AllowDomains, ",") != "api.example.com" {
		t.Fatalf("the live policy is %v", got.AllowDomains)
	}
	third := startKept(t, second.kill(t), m)
	if got := third.held(); got == nil || len(*got) != 0 {
		t.Fatalf("adopted with a policy wider than its last: %v", *got)
	}
	if len(m.alive()) != 0 {
		t.Errorf("the VM that could not be kept still runs: %v", m.alive())
	}
}

// A record whose VM is not there costs its own sandbox, with a clear message,
// and what is left of it goes. TestVMOfAnUnusableRecordStays has the others.
func TestRunningRecordsWithoutTheirVM(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, d hostDisk, m *keptMachine) []func(*keptRuntime)
		want   string
	}{
		{"machine restarted", func(_ *testing.T, _ hostDisk, m *keptMachine) []func(*keptRuntime) {
			m.boot = "boot-2"
			return nil
		}, "can't be taken back"},
		{"refused by the runtime", func(*testing.T, hostDisk, *keptMachine) []func(*keptRuntime) {
			return []func(*keptRuntime){func(r *keptRuntime) { r.refuse = map[string]bool{"sb1": true} }}
		}, "refused by the test"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, m := newHostDisk(t), newKeptMachine(t)
			first := startKept(t, d, m)
			mustCreate(t, first.Node, "sb1")
			mustCreate(t, first.Node, "sb2")
			next := first.kill(t)
			changes := c.change(t, next, m)
			second := startKept(t, next, m, changes...)
			if _, err := second.Get("sb1"); err == nil {
				t.Fatal("sb1 was adopted")
			}
			if !strings.Contains(second.log.String(), c.want) || !strings.Contains(second.log.String(), "sandbox lost") {
				t.Errorf("the log does not say why: %s", second.log)
			}
			if _, err := os.Stat(filepath.Join(next.state, "running", "sb1.rec")); !os.IsNotExist(err) {
				t.Errorf("the unusable record is left: %v", err)
			}
			for _, id := range m.alive() {
				if id == "sb1" {
					t.Error("the VM of sb1 still runs")
				}
			}
		})
	}
}

// rewriteRecord changes the plain text of a running record, as another version
// of Safepit would have written it.
func rewriteRecord(t *testing.T, d hostDisk, id string, change func([]byte) []byte) {
	t.Helper()
	s := newHibernateStore(d.state)
	key, err := s.key(false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.runningPath(id))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := unsealWith(key, runningHeader, id, b)
	if err != nil {
		t.Fatal(err)
	}
	if b, err = sealWith(key, runningHeader, id, change(plain)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.runningPath(id), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A runtime that can't keep VMs (gVisor, local, Firecracker without its
// jailer) has nothing to adopt: its records go, and it says so.
func TestNodeWithoutKeeperDropsRunningRecords(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	next := first.kill(t)
	n, _, log := next.start(t, Config{})
	if _, err := n.Get("sb1"); err == nil {
		t.Fatal("adopted without a Keeper")
	}
	if !strings.Contains(log, "can't take back a running VM") {
		t.Errorf("log: %s", log)
	}
	if _, err := os.Stat(filepath.Join(next.state, "running", "sb1.rec")); !os.IsNotExist(err) {
		t.Errorf("the record is left: %v", err)
	}
}

func TestStopSandboxesNeedsTheNodeStopped(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	if _, err := StopSandboxes(d.state); err == nil || !strings.Contains(err.Error(), "stop the node first") {
		t.Fatalf("with the node running: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	jail := filepath.Join(d.state, "vms", "firecracker", "sb1", "root")
	if err := os.MkdirAll(jail, 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := StopSandboxes(d.state)
	if err != nil || n != 1 {
		t.Fatalf("stopped %d: %v", n, err)
	}
	if _, err := os.Stat(jail); !os.IsNotExist(err) {
		t.Errorf("the jail is left: %v", err)
	}
	ids, _ := newHibernateStore(d.state).listRunning()
	if len(ids) != 0 {
		t.Errorf("records left: %v", ids)
	}
}

// The sessions of a paused sandbox are out of its guest, also for the process
// that takes it back: it has to put them in again.
func TestPausedSandboxTakenBackHasItsSessions(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	createWithAuth(t, n.Node, "sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := guestAuth(n.rt.hookRuntime, "sb1"); got != "" {
		t.Fatalf("paused with %q", got)
	}
	n = startKept(t, n.kill(t), m)
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := guestAuth(n.rt.hookRuntime, "sb1"); got != `{"t":"one"}` {
		t.Errorf("after a restart it runs with %q", got)
	}
}

package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// serviceMachine is a keptMachine whose disks outlast its VMs.
type serviceMachine struct {
	*keptMachine
	disks string // <vm>: the files of a held disk without a VM
	held  map[string]bool
}

func newServiceMachine(t *testing.T) *serviceMachine {
	m := &serviceMachine{newKeptMachine(t), t.TempDir(), map[string]bool{}}
	m.isHere(t)
	return m
}

// isHere makes m the machine that the nodes run on.
func (m *serviceMachine) isHere(t *testing.T) {
	was := bootID
	bootID = func() string { return m.boot }
	t.Cleanup(func() { bootID = was })
}

func copyDir(t *testing.T, to, from string) {
	if err := os.RemoveAll(to); err == nil {
		err = os.CopyFS(to, os.DirFS(from))
		if err != nil {
			t.Errorf("copy a disk: %v", err)
		}
	}
}

// afterPowerCut is the machine as it starts again if its power went now.
func (m *serviceMachine) afterPowerCut(t *testing.T) *serviceMachine {
	c := &serviceMachine{newKeptMachine(t), t.TempDir(), maps.Clone(m.held)}
	c.boot = m.boot + "+"
	copyDir(t, c.disks, m.disks)
	for _, vm := range m.vms {
		if m.held[vm.id] {
			copyDir(t, filepath.Join(c.disks, vm.id), filepath.Join(vm.guest.dir, "root"))
		}
	}
	return c
}

// serviceRuntime is a runtime.Rebooter on a serviceMachine.
type serviceRuntime struct {
	*keptRuntime
	t         *testing.T
	sm        *serviceMachine
	holdErr   error
	rebootErr error
	reboots   []runtime.Spec
	noKeep    bool // as without the jailer
	listenErr error
	onReboot  func(ctx context.Context, id string) error

	mu    sync.Mutex
	syncs int // how often a guest was told to write to its disk
}

func (r *serviceRuntime) EgressListen(id string) (net.Listener, error) {
	if r.listenErr != nil {
		return nil, r.listenErr
	}
	return r.keptRuntime.EgressListen(id)
}

// countSyncs is for bindRuntime.wrap.
func (r *serviceRuntime) countSyncs(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/v1/exec" {
			b, _ := io.ReadAll(q.Body)
			if strings.Contains(string(b), `"cmd":["sync"]`) {
				r.mu.Lock()
				r.syncs++
				r.mu.Unlock()
			}
			q.Body = io.NopCloser(bytes.NewReader(b))
		}
		h.ServeHTTP(w, q)
	})
}

func (r *serviceRuntime) synced() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.syncs
}

func (r *serviceRuntime) HasDisk(id string) bool { return r.sm.held[id] }

func (r *serviceRuntime) HoldDisk(id string) error {
	if r.holdErr == nil {
		r.sm.held[id] = true
	}
	return r.holdErr
}

func (r *serviceRuntime) DropDisk(id string) error {
	delete(r.sm.held, id)
	return os.RemoveAll(filepath.Join(r.sm.disks, id))
}

func (r *serviceRuntime) Halt(ctx context.Context, id string) error {
	if !r.sm.held[id] {
		return errors.New("the disk is not held")
	}
	r.m.mu.Lock()
	_, vm := r.find(id)
	r.m.mu.Unlock()
	if vm == nil {
		return nil
	}
	copyDir(r.t, filepath.Join(r.sm.disks, id), filepath.Join(vm.guest.dir, "root"))
	r.liveMu.Lock()
	delete(r.ended, id)
	r.liveMu.Unlock()
	return r.keptRuntime.Destroy(ctx, id)
}

func (r *serviceRuntime) Reboot(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	r.mu.Lock()
	r.reboots = append(r.reboots, spec)
	r.mu.Unlock()
	if r.onReboot != nil {
		if err := r.onReboot(ctx, spec.ID); err != nil {
			return nil, err
		}
	}
	if r.rebootErr != nil {
		return nil, r.rebootErr
	}
	if slices.Contains(r.m.alive(), spec.ID) {
		r.t.Errorf("a second VM on the disk of %s", spec.ID)
	}
	if !r.sm.held[spec.ID] {
		r.t.Errorf("%s boots without its disk", spec.ID)
	}
	r.bindRuntime.prepare = func(root string) { copyDir(r.t, root, filepath.Join(r.sm.disks, spec.ID)) }
	defer func() { r.bindRuntime.prepare = nil }()
	return r.keptRuntime.Create(ctx, spec)
}

func (r *serviceRuntime) Destroy(ctx context.Context, id string) error {
	err := r.keptRuntime.Destroy(ctx, id)
	if err == nil && !r.dead() {
		return r.DropDisk(id)
	}
	return err
}

func (r *serviceRuntime) SweepDisks(keep map[string]bool) error {
	for id := range maps.Clone(r.sm.held) {
		if !keep[id] {
			if err := r.DropDisk(id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *serviceRuntime) Keep(id string) (*runtime.Kept, error) {
	if r.noKeep {
		return nil, runtime.ErrNotKept
	}
	return r.keptRuntime.Keep(id)
}

var _ runtime.Rebooter = (*serviceRuntime)(nil)

type serviceNode struct {
	keptNode
	srt *serviceRuntime
}

func startServices(t *testing.T, d hostDisk, m *serviceMachine, change ...func(*serviceRuntime)) serviceNode {
	t.Helper()
	k := &keptRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}, m: m.keptMachine}
	rt := &serviceRuntime{keptRuntime: k, t: t, sm: m}
	for _, c := range change {
		c(rt)
	}
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	log := &strings.Builder{}
	n := New(Config{ID: "n1", Runtime: rt, Snapshots: disk, StateDir: d.state, EgressHostAccess: true, IdleTimeout: time.Nanosecond,
		HibernateAfter: time.Nanosecond, Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: log}, nil))})
	s := serviceNode{keptNode{Node: n, rt: k, disk: d}, rt}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(log.String())
		}
		k.stateMu.Lock()
		done := k.killed || k.closed
		k.stateMu.Unlock()
		if !done {
			s.Close()
		}
	})
	return s
}

func (n serviceNode) makeService(t *testing.T, id string) {
	t.Helper()
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, Env: map[string]string{"API_KEY": testEnvSecret}, VCPUs: 1, MemoryMiB: 256, DiskMiB: 1000,
		Egress: &proto.EgressPolicy{AllowDomains: []string{"api.example.com"}, InterceptTLS: true}, RestartPolicy: proto.RestartAlways}); err != nil {
		t.Fatal(err)
	}
}

func (n serviceNode) is(t *testing.T, id, state string) *proto.NodeSandbox {
	t.Helper()
	s, err := n.Get(id)
	if err != nil || s.State != state {
		t.Fatalf("%s: %+v, %v; want it %s", id, s, err, state)
	}
	return s
}

// due lets a service that waits start with the next tick.
func (n serviceNode) due(t *testing.T, id string) {
	e := n.entry(t, id)
	e.op.Lock()
	defer e.op.Unlock()
	e.service.next = time.Time{}
}

func (n serviceNode) told() []string {
	evs, _ := n.events.next()
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

func TestServiceComesBackAfterAPowerCut(t *testing.T) {
	d, m := newHostDisk(t), newServiceMachine(t)
	first := startServices(t, d, m)
	first.makeService(t, "sb1")
	runIn(t, first.entry(t, "sb1"), "echo kept > note")
	ca := string(first.entry(t, "sb1").proxy.CACertPEM())
	if s := first.is(t, "sb1", proto.StateRunning); s.RestartPolicy != "always" || *s.Restarts != 0 {
		t.Fatalf("%+v", s)
	}
	// Neither idle nor hibernated, though the node does that at once.
	for range 3 {
		first.reap(t.Context())
	}
	first.is(t, "sb1", proto.StateRunning)

	m2 := m.afterPowerCut(t)
	next := first.kill(t)
	m2.isHere(t)
	second := startServices(t, next, m2)
	if got := heldIDs(t, second.Node); !slices.Equal(got, []string{"sb1"}) {
		t.Fatalf("held: %v", got)
	}
	second.is(t, "sb1", proto.StateRestarting)
	if _, err := second.acquire(t.Context(), "sb1"); !errors.As(err, new(*restartingError)) {
		t.Fatalf("a call to it: %v", err)
	}
	second.reap(t.Context())
	s := second.is(t, "sb1", proto.StateRunning)
	if *s.Restarts != 1 || s.RestartReason != "its server started again" || s.RestartedAt == nil {
		t.Errorf("%+v", s.RestartStatus)
	}
	e := second.entry(t, "sb1")
	if got := runIn(t, e, "cat note; echo $API_KEY $SAFEPIT_SANDBOX_ID"); got != "kept\n"+testEnvSecret+" sb1\n" {
		t.Errorf("in it: %q", got)
	}
	if string(e.proxy.CACertPEM()) != ca || !slices.Equal(e.policy.AllowDomains, []string{"api.example.com"}) {
		t.Error("it has another CA or policy")
	}
	spec := second.srt.reboots[0]
	if !spec.HoldStart || !spec.Durable || spec.MemoryMiB != 256 {
		t.Errorf("booted as %+v", spec)
	}
	if got := second.told(); len(got) < 2 || !slices.Equal(got[len(got)-2:], []string{"sandbox.restarting", "sandbox.restarted"}) {
		t.Errorf("told: %v", got)
	}
	if err := second.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := second.records.listServices(); len(ids) != 0 || len(m2.held) != 0 {
		t.Errorf("left of a deleted one: %v %v", ids, m2.held)
	}
}

// Whatever a node was doing when the power went, the next one has a service
// whole or not at all, and never loses one that was there before.
func TestPowerCutAtEachStep(t *testing.T) {
	ops := map[string]struct {
		before bool // there is a service when it begins
		gone   bool // it may be gone
		do     func(t *testing.T, n serviceNode) error
	}{
		"create": {false, true, func(t *testing.T, n serviceNode) error { n.makeService(t, "sb1"); return nil }},
		"policy": {true, false, func(t *testing.T, n serviceNode) error {
			return n.SetEgress("sb1", proto.EgressPolicy{AllowDomains: []string{"b.example.com"}})
		}},
		"pause and resume": {true, false, func(t *testing.T, n serviceNode) error {
			_, err := n.Pause(t.Context(), "sb1")
			if err == nil {
				_, err = n.Resume(t.Context(), "sb1")
			}
			return err
		}},
		"restart": {true, false, func(t *testing.T, n serviceNode) error {
			n.rt.end("sb1", "it stopped by itself")
			n.reap(t.Context())
			n.due(t, "sb1")
			n.reap(t.Context())
			return nil
		}},
		"rebuild": {true, false, func(t *testing.T, n serviceNode) error {
			e := n.entry(t, "sb1")
			e.op.Lock()
			defer e.op.Unlock()
			next, err := n.stage(t.Context(), e, n.cfg.Runtime.Create)
			if err != nil {
				return err
			}
			if err := errors.Join(n.introduce(t.Context(), e, next)); err != nil {
				return err
			}
			runIn(t, next, "echo kept > note") // moveFiles, which needs a real system
			if err := n.handService(t.Context(), e, next); err != nil {
				return err
			}
			n.replaceBy(e, next)
			n.keep(e)
			return nil
		}},
		"destroy": {true, true, func(t *testing.T, n serviceNode) error { return n.Destroy(t.Context(), "sb1") }},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			d, m := newHostDisk(t), newServiceMachine(t)
			first := startServices(t, d, m)
			if op.before {
				first.makeService(t, "sb1")
				runIn(t, first.entry(t, "sb1"), "echo kept > note")
			}
			type cut struct {
				step string
				d    hostDisk
				m    *serviceMachine
			}
			var cuts []cut
			first.records.atStep = func(step string) {
				cuts = append(cuts, cut{step, d.crashed(t), m.afterPowerCut(t)})
			}
			first.rt.onDestroy = func(_ context.Context, id string) error { first.records.step("destroying the VM " + id); return nil }
			if err := op.do(t, first); err != nil {
				t.Fatal(err)
			}
			first.records.atStep("done")
			first.records.atStep = nil
			if len(cuts) < 3 {
				t.Fatalf("only %d steps", len(cuts))
			}
			for i, c := range cuts {
				t.Run(fmt.Sprintf("%d %s", i, c.step), func(t *testing.T) {
					c.m.isHere(t)
					n := startServices(t, c.d, c.m)
					if s, err := n.Get("sb1"); err == nil && s.State == proto.StateRestarting {
						n.due(t, "sb1") // one that had ended before waits
					}
					n.reap(t.Context())
					if len(heldIDs(t, n.Node)) == 0 {
						if !op.gone || name == "create" && c.step == "done" {
							t.Fatal("the service is lost")
						}
						if len(c.m.held) != 0 {
							t.Errorf("disks of nobody: %v", c.m.held)
						}
						return
					}
					if name == "destroy" && c.step == "done" {
						t.Fatal("a deleted sandbox is back")
					}
					if s, _ := n.Get("sb1"); s.State == proto.StatePaused {
						if name != "pause and resume" || s.PauseReason != proto.PausedByUser || c.step == "done" {
							t.Fatalf("it is paused: %+v", s)
						}
						if _, err := n.Resume(t.Context(), "sb1"); err != nil {
							t.Fatal(err)
						}
					}
					n.is(t, "sb1", proto.StateRunning)
					if op.before {
						if got := runIn(t, n.entry(t, "sb1"), "cat note"); got != "kept\n" {
							t.Errorf("its files: %q", got)
						}
					}
					if len(c.m.held) != 1 || !c.m.held[n.entry(t, "sb1").vm()] {
						t.Errorf("disks: %v", c.m.held)
					}
				})
			}
		})
	}
}

func TestServiceThatEndsIsNotStartedInATightLoop(t *testing.T) {
	n := startServices(t, newHostDisk(t), newServiceMachine(t))
	n.makeService(t, "sb1")
	runIn(t, n.entry(t, "sb1"), "echo kept > note")
	n.rt.end("sb1", "it ran out of memory (256 MiB)")
	n.reap(t.Context())
	s := n.is(t, "sb1", proto.StateRestarting)
	if s.RestartReason != "it ran out of memory (256 MiB)" || n.endedReasons()["sb1"] != "" {
		t.Fatalf("%+v", s.RestartStatus)
	}
	n.reap(t.Context()) // too early
	if len(n.srt.reboots) != 0 {
		t.Fatal("started again without a pause")
	}
	n.srt.rebootErr = errors.New("no /dev/kvm on host7")
	for i := range 12 {
		n.due(t, "sb1")
		n.reap(t.Context())
		s = n.is(t, "sb1", proto.StateRestarting)
		e := n.entry(t, "sb1")
		if wait := time.Until(e.service.next); wait > maxRestartPause || wait < restartDelay(i+2)-time.Second {
			t.Fatalf("after %d failures it waits %s", i+1, wait)
		}
	}
	if *s.Restarts != 12 || !strings.HasPrefix(s.RestartReason, "it did not start again") || strings.Contains(s.RestartReason, "host7") {
		t.Fatalf("%d %+v", *s.Restarts, s.RestartStatus)
	}
	if got := heldIDs(t, n.Node); len(got) != 1 {
		t.Fatalf("held: %v", got)
	}
	// It still has its disk.
	n.srt.rebootErr = nil
	n.due(t, "sb1")
	n.reap(t.Context())
	n.is(t, "sb1", proto.StateRunning)
	if got := runIn(t, n.entry(t, "sb1"), "cat note"); got != "kept\n" {
		t.Errorf("its files: %q", got)
	}
	if restartDelay(1) != time.Second || restartDelay(100) != maxRestartPause {
		t.Error("the pauses are not what the docs say")
	}
}

func TestPauseAndDeleteWinOverTheRestart(t *testing.T) {
	d, m := newHostDisk(t), newServiceMachine(t)
	first := startServices(t, d, m)
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		first.makeService(t, id)
	}
	if _, err := first.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Suspend(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	first.rt.end("sb3", "it stopped by itself")
	first.reap(t.Context())
	if _, err := first.Pause(t.Context(), "sb3"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(must(first.SetRestartPolicy("sb3", "no"))); !errors.Is(err, errDropDown) {
		t.Errorf("a sandbox without a VM gave up its disk: %v", err)
	}
	m2 := m.afterPowerCut(t)
	next := first.kill(t)
	m2.isHere(t)
	n := startServices(t, next, m2)
	for range 3 {
		n.reap(t.Context())
	}
	for id, why := range map[string]string{"sb1": proto.PausedByUser, "sb2": proto.PausedBySuspension, "sb3": proto.PausedByUser} {
		if s := n.is(t, id, proto.StatePaused); s.PauseReason != why {
			t.Errorf("%s: paused by %q", id, s.PauseReason)
		}
	}
	if _, err := n.Fork(t.Context(), "sb1", "sb9"); !errors.Is(err, errDown) {
		t.Errorf("a fork without a memory: %v", err)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	n.is(t, "sb1", proto.StateRunning)
	if _, err := n.Unsuspend(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	n.is(t, "sb2", proto.StateRunning)
	if err := n.Destroy(t.Context(), "sb3"); err != nil {
		t.Fatal(err)
	}
	if m2.held["sb3"] {
		t.Error("the disk of a deleted sandbox is kept")
	}
}

func must(_ *proto.NodeSandbox, err error) error { return err }

func TestServiceOutlivesItsNode(t *testing.T) {
	for _, jailed := range []bool{true, false} {
		for _, how := range []string{"Close", "kill -9"} {
			t.Run(fmt.Sprintf("%s, kept %v", how, jailed), func(t *testing.T) {
				d, m := newHostDisk(t), newServiceMachine(t)
				first := startServices(t, d, m, func(r *serviceRuntime) { r.noKeep = !jailed })
				first.makeService(t, "sb1")
				runIn(t, first.entry(t, "sb1"), "echo kept > note")
				if how == "Close" {
					if err := first.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					if d = first.kill(t); !jailed { // its VM goes with it
						m = m.afterPowerCut(t)
						m.boot = "boot-1"
						m.isHere(t)
					}
				}
				n := startServices(t, d, m)
				n.reap(t.Context())
				s := n.is(t, "sb1", proto.StateRunning)
				if want := map[bool]int{true: 0, false: 1}[jailed]; *s.Restarts != want {
					t.Errorf("%d restarts, want %d", *s.Restarts, want)
				}
				if got := runIn(t, n.entry(t, "sb1"), "cat note"); got != "kept\n" {
					t.Errorf("its files: %q", got)
				}
			})
		}
	}
}

func TestSetRestartPolicy(t *testing.T) {
	n := startServices(t, newHostDisk(t), newServiceMachine(t))
	mustCreate(t, n.Node, "sb1")
	hibernate(t, n.Node, "sb1")
	if _, err := n.SetRestartPolicy("sb1", "always"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	n.is(t, "sb1", proto.StateHibernated) // a client paused it
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if !n.srt.sm.held["sb1"] {
		t.Error("its disk is not kept once it runs")
	}
	if _, err := n.SetRestartPolicy("sb1", "no"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := n.records.listServices(); len(ids) != 0 || n.srt.sm.held["sb1"] || n.is(t, "sb1", proto.StateRunning).RestartPolicy != "" {
		t.Error("the policy is still there")
	}
	// One that slept for being idle wakes.
	n.reap(t.Context())
	n.reap(t.Context())
	if s, _ := n.Get("sb1"); s.State == proto.StateRunning {
		t.Fatal("an ordinary sandbox does not sleep")
	}
	if _, err := n.SetRestartPolicy("sb1", "always"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	n.is(t, "sb1", proto.StateRunning)
	if _, err := n.SetRestartPolicy("sb1", "sometimes"); err == nil {
		t.Error("a policy that nobody knows was taken")
	}
	n.srt.holdErr = errors.New("disk full")
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb2", RestartPolicy: "always"}); err == nil {
		t.Error("created without a disk that is kept")
	}
	if ids, _ := n.records.listServices(); !slices.Equal(ids, []string{"sb1"}) {
		t.Errorf("records: %v", ids)
	}
}

// A file that came back empty after a power cut costs its own sandbox, and
// nothing of it is deleted.
func TestEmptyRestartRecordCostsOnlyItsSandbox(t *testing.T) {
	d, m := newHostDisk(t), newServiceMachine(t)
	first := startServices(t, d, m)
	first.makeService(t, "sb1")
	first.makeService(t, "sb2")
	m2 := m.afterPowerCut(t)
	next := first.kill(t)
	rec := filepath.Join(next.state, "restart", "sb1.rec")
	if err := os.WriteFile(rec, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m2.isHere(t)
	n := startServices(t, next, m2)
	n.reap(t.Context())
	n.is(t, "sb2", proto.StateRunning)
	if _, err := os.Stat(rec); err != nil || !m2.held["sb1"] {
		t.Errorf("the record or the disk is gone: %v %v", err, m2.held)
	}
}

// The next node may have a runtime that can't: the sandbox waits for the old
// one.
func TestServiceWaitsForItsRuntime(t *testing.T) {
	d, m := newHostDisk(t), newServiceMachine(t)
	first := startServices(t, d, m)
	first.makeService(t, "sb1")
	n, _, _ := first.kill(t).start(t, Config{})
	n.reap(t.Context())
	s, err := n.Get("sb1")
	if err != nil || s.State != proto.StateRestarting || !strings.Contains(s.RestartReason, "firecracker") {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestNodeWithoutHeldDisksRefusesThePolicy(t *testing.T) {
	n, _, _ := newHostDisk(t).start(t, Config{})
	if slices.Contains(n.features(), proto.NodeFeatureRestart) {
		t.Error("it says that it can")
	}
	mustCreate(t, n, "sb1")
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	for _, c := range [][3]string{
		{"POST", "/internal/v1/sandboxes", `{"id":"sb2","restart_policy":"always"}`},
		{"PUT", "/internal/v1/sandboxes/sb1/restart-policy", `{"restart_policy":"always"}`},
	} {
		req, _ := http.NewRequest(c[0], srv.URL+c[1], strings.NewReader(c[2]))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b := new(strings.Builder)
		_ = resp.Write(b)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotImplemented || !strings.Contains(b.String(), `"code":"not_supported"`) {
			t.Errorf("%s: %s", c[1], b)
		}
	}
	if n.Count() != 1 {
		t.Error("a refused create left a sandbox")
	}
}

// A socket that can't be opened at the start of the node must not cost a service
// its disk.
func TestProxyThatFailsAtTheStartKeepsTheDisk(t *testing.T) {
	d, m := newHostDisk(t), newServiceMachine(t)
	first := startServices(t, d, m)
	first.makeService(t, "sb1")
	runIn(t, first.entry(t, "sb1"), "echo kept > note")
	n := startServices(t, first.kill(t), m, func(r *serviceRuntime) { r.listenErr = errors.New("too many open files") })
	if !m.held["sb1"] {
		t.Fatal("its disk is gone")
	}
	n.srt.listenErr = nil
	n.reap(t.Context())
	n.is(t, "sb1", proto.StateRunning)
	if got := runIn(t, n.entry(t, "sb1"), "cat note"); got != "kept\n" {
		t.Errorf("its files: %q", got)
	}
}

// Without its memory, what a service had not written to its disk is lost.
func TestServiceSyncsBeforeItStops(t *testing.T) {
	for name, stop := range map[string]func(n serviceNode) error{
		"pause":   func(n serviceNode) error { return must(n.Pause(context.Background(), "sb1")) },
		"suspend": func(n serviceNode) error { return must(n.Suspend(context.Background(), "sb1")) },
		"close":   func(n serviceNode) error { return n.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			n := startServices(t, newHostDisk(t), newServiceMachine(t), func(r *serviceRuntime) { r.bindRuntime.wrap = r.countSyncs })
			n.makeService(t, "sb1")
			if err := stop(n); err != nil {
				t.Fatal(err)
			}
			if n.srt.synced() != 1 {
				t.Errorf("the guest wrote to its disk %d times", n.srt.synced())
			}
		})
	}
}

// However many services never boot, healthy ones find a place.
func TestBrokenServicesHoldUpNoHealthyOne(t *testing.T) {
	n := startServices(t, newHostDisk(t), newServiceMachine(t))
	for i := range 12 {
		id := fmt.Sprintf("bad%d", i)
		n.makeService(t, id)
		n.rt.end(id, "it stopped by itself")
	}
	n.makeService(t, "good")
	n.reap(t.Context())
	for i := range 12 {
		n.due(t, fmt.Sprintf("bad%d", i))
	}
	ctx, cancel := context.WithCancel(t.Context())
	n.srt.onReboot = func(ctx context.Context, id string) error {
		if id == "good" {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	n.startReap(ctx, &wg)
	e := n.entry(t, "good") // as after a restart of the machine
	e.op.Lock()
	e.state.set(proto.StateRestarting)
	e.op.Unlock()
	for end := time.Now().Add(5 * time.Second); e.state.get() != proto.StateRunning; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the healthy one waits for the broken ones")
		}
		n.startReap(ctx, &wg)
	}
}

// A boot that takes the machine down is a failure too, though nobody saw it.
func TestBootThatTakesTheMachineDownCounts(t *testing.T) {
	d, m := newHostDisk(t), newServiceMachine(t)
	n := startServices(t, d, m)
	n.makeService(t, "sb1")
	n.rt.end("sb1", "it stopped by itself")
	n.reap(t.Context())
	for want := 2; want < 5; want++ {
		var next hostDisk
		var m2 *serviceMachine
		n.srt.onReboot = func(context.Context, string) error {
			next, m2 = n.disk.crashed(t), n.srt.sm.afterPowerCut(t)
			return errors.New("the machine is gone")
		}
		n.due(t, "sb1")
		n.reap(t.Context())
		m2.isHere(t)
		n = startServices(t, next, m2)
		s := n.entry(t, "sb1").service
		if wait := time.Until(s.next); s.failures != want || wait < restartDelay(want)-time.Second {
			t.Fatalf("%d failures, waits %s; want %d", s.failures, wait, want)
		}
	}
}

// Who pauses or deletes a sandbox doesn't wait for its boot.
func TestPauseAndDeleteStopABoot(t *testing.T) {
	for name, c := range map[string]struct {
		do    func(n serviceNode) error
		state string
	}{
		"pause":   {func(n serviceNode) error { return must(n.Pause(context.Background(), "sb1")) }, proto.StatePaused},
		"suspend": {func(n serviceNode) error { return must(n.Suspend(context.Background(), "sb1")) }, proto.StatePaused},
		"delete":  {func(n serviceNode) error { return n.Destroy(context.Background(), "sb1") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			n := startServices(t, newHostDisk(t), newServiceMachine(t))
			n.makeService(t, "sb1")
			n.rt.end("sb1", "it stopped by itself")
			n.reap(t.Context())
			n.due(t, "sb1")
			booting := make(chan struct{})
			n.srt.onReboot = func(ctx context.Context, _ string) error {
				close(booting)
				select {
				case <-ctx.Done():
				case <-time.After(3 * time.Second):
				}
				return errors.New("it does not answer")
			}
			var wg sync.WaitGroup
			defer wg.Wait()
			n.startReap(t.Context(), &wg)
			<-booting
			start := time.Now()
			if err := c.do(n); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("it waited %s for the boot", took)
			}
			if c.state == "" {
				if n.Count() != 0 {
					t.Error("it is still there")
				}
				return
			}
			if s := n.is(t, "sb1", c.state); *s.Restarts != 0 {
				t.Errorf("a stopped start counts: %d", *s.Restarts)
			}
		})
	}
}

// A delete that fails half way is tried again, and nothing starts the sandbox.
func TestDeleteOfAServiceThatIsDownIsTriedAgain(t *testing.T) {
	n := startServices(t, newHostDisk(t), newServiceMachine(t))
	n.makeService(t, "sb1")
	n.rt.end("sb1", "it stopped by itself")
	n.reap(t.Context())
	inTheWay := n.records.runningPath("sb1")
	if err := os.MkdirAll(filepath.Join(inTheWay, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := n.Destroy(t.Context(), "sb1"); err == nil {
		t.Fatal("the delete did not fail")
	}
	n.reap(t.Context())
	if err := os.RemoveAll(inTheWay); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	if n.Count() != 0 || len(n.srt.reboots) != 0 {
		t.Errorf("%d sandboxes, %d boots", n.Count(), len(n.srt.reboots))
	}
}

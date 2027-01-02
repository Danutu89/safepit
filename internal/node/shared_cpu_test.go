package node

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// cpuMachine has the CPUs of VMs on a clock of its own.
type cpuMachine struct {
	mu   sync.Mutex
	now  time.Time
	own  float64            // vCPUs of a VM that boots
	want map[string]float64 // what runs in each sandbox takes, if it gets it
	vms  map[string]*cpuVM
	fail error
	// online are the sandboxes that got more CPUs for a burst.
	online []string
}

type cpuVM struct {
	used time.Duration
	max  float64
}

func newCPUMachine(own float64) *cpuMachine {
	return &cpuMachine{now: time.Now(), own: own, want: map[string]float64{}, vms: map[string]*cpuVM{}}
}

func (m *cpuMachine) vm(id string) *cpuVM {
	if m.vms[id] == nil {
		m.vms[id] = &cpuVM{max: m.own}
	}
	return m.vms[id]
}

func (m *cpuMachine) ended(id string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.vms, id)
}

func (m *cpuMachine) takes(id string, vcpus float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.want[id] = vcpus
}

func (m *cpuMachine) has(id string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.vm(id).max
}

// pass has d go by for the sandboxes that run, and n look at them as often as
// it does.
func (m *cpuMachine) pass(t *testing.T, n *Node, d time.Duration) {
	t.Helper()
	for end := m.now.Add(d); m.now.Before(end); {
		step := min(20*time.Second, end.Sub(m.now))
		for _, s := range n.List() {
			if s.State == proto.StateRunning {
				m.mu.Lock()
				vm := m.vm(s.ID)
				vm.used += time.Duration(min(m.want[s.ID], vm.max) * float64(step))
				m.mu.Unlock()
			}
		}
		m.now = m.now.Add(step)
		n.watchCPUs(t.Context(), m.now)
	}
}

func (r *hookRuntime) CPUUsed(id string) (time.Duration, error) {
	if r.cpus == nil {
		return 0, runtime.ErrNoCPULimit
	}
	r.cpus.mu.Lock()
	defer r.cpus.mu.Unlock()
	return r.cpus.vm(id).used, r.cpus.fail
}

func (r *hookRuntime) LimitCPU(id string, vcpus float64) error {
	if r.cpus == nil {
		return runtime.ErrNoCPULimit
	}
	r.cpus.mu.Lock()
	defer r.cpus.mu.Unlock()
	if r.cpus.fail != nil {
		return r.cpus.fail
	}
	r.cpus.vm(id).max = vcpus
	return nil
}

var shared = proto.NodeGuard{CPU: &proto.CPUGuard{}}

func (m *cpuMachine) make(t *testing.T, n *Node, id string, vcpus int) {
	t.Helper()
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, VCPUs: vcpus}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.vm(id).max = float64(vcpus)
	m.mu.Unlock()
	mustGuard(t, n, id, shared)
}

// wantCPU checks what a sandbox has and what its GET says of it.
func (m *cpuMachine) wantCPU(t *testing.T, n *Node, id string, vcpus float64, reason string) *proto.CPULimit {
	t.Helper()
	s, err := n.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.has(id); got != vcpus || (s.CPULimit != nil) != (reason != "") || reason != "" && (s.CPULimit.Reason != reason || s.CPULimit.VCPUs != vcpus) {
		t.Fatalf("%s has %v vCPUs and says %+v, want %v %q", id, got, s.CPULimit, vcpus, reason)
	}
	return s.CPULimit
}

// cpuEvents takes the events of CPU limits that wait, as "type reason".
func cpuEvents(n *Node) (out []proto.NodeEvent) {
	n.events.mu.Lock()
	defer n.events.mu.Unlock()
	for _, ev := range n.events.waiting {
		if ev.CPULimit != nil {
			out = append(out, ev)
		}
	}
	n.events.waiting = nil
	return out
}

func wantEvents(t *testing.T, n *Node, want ...string) []proto.NodeEvent {
	t.Helper()
	evs := cpuEvents(n)
	var got []string
	for _, ev := range evs {
		s := ev.SandboxID + " " + strings.TrimPrefix(ev.Type, "sandbox.cpu_") + " " + ev.CPULimit.Reason
		if ev.ConstantUse {
			s += " itself"
		}
		got = append(got, s)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events %q, want %q", got, want)
	}
	return evs
}

func idleLoad(time.Time) (cpuLoad, error) { return cpuLoad{free: 90, cpus: 16}, nil }

func sharedNode(t *testing.T, own float64) (*Node, *cpuMachine) {
	t.Helper()
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	m := newCPUMachine(own)
	rt.cpus, n.cpus.load = m, idleLoad
	return n, m
}

// An hour at 90% or more of its vCPUs, however often it slept meanwhile, and
// the owner has 1 for a day, or longer if it goes on.
func TestConstantUse(t *testing.T) {
	n, m := sharedNode(t, 4)
	for _, id := range []string{"hot", "warm"} {
		m.make(t, n, id, 4)
	}
	m.make(t, n, "one", 1)
	m.takes("hot", 4)
	m.takes("warm", 3.5) // 87%
	m.pass(t, n, 30*time.Minute)
	if _, err := n.Pause(t.Context(), "hot"); err != nil {
		t.Fatal(err)
	}
	m.pass(t, n, 5*time.Hour) // asleep, which counts for nothing
	if _, err := n.Resume(t.Context(), "hot"); err != nil {
		t.Fatal(err)
	}
	m.pass(t, n, 28*time.Minute)
	m.wantCPU(t, n, "hot", 4, "")
	wantEvents(t, n)
	m.pass(t, n, 8*time.Minute)
	l := m.wantCPU(t, n, "hot", 1, proto.CPUConstantUse)
	if d := l.Until.Sub(l.Since); d != 24*time.Hour {
		t.Errorf("for %s", d)
	}
	wantEvents(t, n, "hot limited constant_use itself")
	m.wantCPU(t, n, "warm", 4, "")

	// The gateway says so to the others, and again to the first.
	told := proto.NodeGuard{CPU: &proto.CPUGuard{Limited: &proto.CPULimited{Since: l.Since, Until: l.Until}}}
	for _, id := range []string{"hot", "warm", "one"} {
		mustGuard(t, n, id, told)
	}
	m.wantCPU(t, n, "warm", 1, proto.CPUConstantUse)
	m.wantCPU(t, n, "one", 1, "") // it has no fewer than before
	wantEvents(t, n, "warm limited constant_use")

	// It goes on with the one that it has, so the day begins again.
	m.takes("warm", 0.8)
	m.pass(t, n, 66*time.Minute)
	if next := m.wantCPU(t, n, "hot", 1, proto.CPUConstantUse); !next.Since.Equal(l.Since) || next.Until.Sub(l.Until) < time.Hour {
		t.Errorf("%+v after %+v", next, l)
	}
	wantEvents(t, n, "hot limited constant_use itself")
	m.takes("hot", 0)
	m.pass(t, n, 23*time.Hour+30*time.Minute)
	m.wantCPU(t, n, "hot", 1, proto.CPUConstantUse)
	m.wantCPU(t, n, "warm", 4, "")
	m.pass(t, n, time.Hour)
	m.wantCPU(t, n, "hot", 4, "")
	wantEvents(t, n, "warm restored constant_use", "hot restored constant_use")

	// One with a single vCPU can do it as well, without having fewer itself.
	m.takes("one", 1)
	m.pass(t, n, 66*time.Minute)
	m.wantCPU(t, n, "one", 1, "")
	wantEvents(t, n, "one limited constant_use itself")
}

// Somebody ends the limit, or takes the sharing away.
func TestCPULimitIsLifted(t *testing.T) {
	n, m := sharedNode(t, 4)
	m.make(t, n, "sb1", 4)
	m.takes("sb1", 4)
	m.pass(t, n, 66*time.Minute)
	m.wantCPU(t, n, "sb1", 1, proto.CPUConstantUse)
	at := time.Now()
	lifted := proto.NodeGuard{CPU: &proto.CPUGuard{Lifted: &at}}
	m.pass(t, n, 50*time.Minute)
	mustGuard(t, n, "sb1", lifted)
	m.wantCPU(t, n, "sb1", 4, "")
	m.pass(t, n, 55*time.Minute) // of a new hour
	m.wantCPU(t, n, "sb1", 4, "")
	m.pass(t, n, 11*time.Minute)
	m.wantCPU(t, n, "sb1", 1, proto.CPUConstantUse)
	cpuEvents(n)

	// The machine refuses for a moment.
	m.fail = errors.New("busy")
	mustGuard(t, n, "sb1", proto.NodeGuard{})
	wantEvents(t, n)
	m.fail = nil
	m.pass(t, n, time.Minute)
	m.wantCPU(t, n, "sb1", 4, "")
	wantEvents(t, n, "sb1 restored constant_use")
	m.pass(t, n, 10*time.Hour)
	m.wantCPU(t, n, "sb1", 4, "") // nobody counts
}

// The VM is another one after it was hibernated, and the node after an upgrade.
func TestCPULimitSurvives(t *testing.T) {
	d, vms, m := newHostDisk(t), newKeptMachine(t), newCPUMachine(4)
	start := func() keptNode {
		n := startKept(t, d, vms, func(r *keptRuntime) { r.cpus = m })
		n.cpus.load = idleLoad
		return n
	}
	n := start()
	m.make(t, n.Node, "sb1", 4)
	m.takes("sb1", 4)
	m.pass(t, n.Node, 40*time.Minute)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = start()
	m.pass(t, n.Node, 25*time.Minute) // with the 40 of before
	was := m.wantCPU(t, n.Node, "sb1", 1, proto.CPUConstantUse)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if m.has("sb1") != 1 {
		t.Error("the VM has all of its vCPUs while no node runs")
	}
	n = start()
	cpuEvents(n.Node)
	if l := m.wantCPU(t, n.Node, "sb1", 1, proto.CPUConstantUse); !sameLimit(l, was) {
		t.Errorf("%+v, want %+v", l, was)
	}
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	wantState(t, n.Node, "sb1", proto.StateHibernated)
	if m.vms["sb1"] != nil {
		t.Fatal("there is a VM")
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	m.wantCPU(t, n.Node, "sb1", 1, proto.CPUConstantUse)
	wantEvents(t, n.Node)
}

func TestBusyMachine(t *testing.T) {
	n, m := sharedNode(t, 4)
	load := cpuLoad{pressure: 50, free: 30, cpus: 16}
	n.cpus.load = func(time.Time) (cpuLoad, error) { return load, nil }
	m.make(t, n, "big", 8)
	m.make(t, n, "three", 3)
	m.make(t, n, "light", 4)
	m.make(t, n, "one", 1)
	for id, v := range map[string]float64{"big": 6, "three": 2, "light": 0.9, "one": 1} {
		m.takes(id, v)
	}
	m.pass(t, n, 30*time.Minute) // programs wait, but CPUs are free
	m.wantCPU(t, n, "big", 8, "")
	load.free = 5
	m.pass(t, n, time.Minute)
	m.wantCPU(t, n, "big", 4, proto.CPUBusyServer)
	m.wantCPU(t, n, "three", 1.5, proto.CPUBusyServer)
	m.wantCPU(t, n, "light", 4, "")
	m.wantCPU(t, n, "one", 1, "")
	if evs := cpuEvents(n); len(evs) != 2 || evs[0].ConstantUse {
		t.Errorf("%+v", evs)
	}
	load.pressure = 80
	m.pass(t, n, time.Minute)
	m.wantCPU(t, n, "big", 1, proto.CPUBusyServer)
	m.wantCPU(t, n, "three", 1, proto.CPUBusyServer)

	// The limited ones wait for a CPU too, which is no reason to go on, but there
	// must be room for what they get back.
	load.free = 15
	m.pass(t, n, 10*time.Minute)
	m.wantCPU(t, n, "big", 1, proto.CPUBusyServer)
	m.wantCPU(t, n, "three", 1, proto.CPUBusyServer)
	cpuEvents(n)
	load.free = 23 // 3.7 CPUs, of which 1.6 are to stay free
	m.pass(t, n, 10*time.Minute)
	wantEvents(t, n, "three restored busy_server")
	m.wantCPU(t, n, "three", 3, "")
	m.wantCPU(t, n, "big", 1, proto.CPUBusyServer)
	load.free = 50
	m.pass(t, n, time.Minute)
	m.wantCPU(t, n, "big", 8, "")

	// Six hours at most, and not again before it was looked at anew.
	load.free = 0
	m.pass(t, n, time.Minute)
	m.wantCPU(t, n, "big", 1, proto.CPUBusyServer)
	m.pass(t, n, 6*time.Hour)
	m.wantCPU(t, n, "big", 8, "")
	m.pass(t, n, 10*time.Minute)
	m.wantCPU(t, n, "big", 8, "")
	m.pass(t, n, 8*time.Minute)
	m.wantCPU(t, n, "big", 1, proto.CPUBusyServer)
	mustGuard(t, n, "big", proto.NodeGuard{})
	m.wantCPU(t, n, "big", 8, "")
}

func TestNoCPULimitWhereThereCantBeOne(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	n.cpus.load = func(time.Time) (cpuLoad, error) { return cpuLoad{pressure: 100, cpus: 4}, nil }
	mustCreate(t, n, "sb1")
	l := &proto.CPULimited{Since: time.Now(), Until: time.Now().Add(time.Hour)}
	if s := mustGuard(t, n, "sb1", proto.NodeGuard{CPU: &proto.CPUGuard{Limited: l}}); s.CPULimit != nil {
		t.Errorf("%+v", s.CPULimit)
	}
	n.watchCPUs(t.Context(), time.Now())
	if !n.cpus.cannot {
		t.Error("nobody was told")
	}
	// A machine that doesn't measure its pressure is not busy.
	rt.cpus = newCPUMachine(4)
	n.cpus.load = func(time.Time) (cpuLoad, error) { return cpuLoad{}, os.ErrNotExist }
	rt.cpus.make(t, n, "sb2", 4)
	rt.cpus.takes("sb2", 3)
	rt.cpus.pass(t, n, time.Hour)
	rt.cpus.wantCPU(t, n, "sb2", 4, "")
	if !n.cpus.blind {
		t.Error("nobody was told")
	}
}

func TestProcLoad(t *testing.T) {
	dir := t.TempDir()
	p := &procLoad{pressure: filepath.Join(dir, "cpu"), stat: filepath.Join(dir, "stat")}
	write := func(psi, stat string) {
		for path, s := range map[string]string{p.pressure: psi, p.stat: stat} {
			if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	const psi = "some avg10=1.00 avg60=42.50 avg300=3.00 total=123\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	now := time.Now()
	if _, err := p.look(now); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	write(psi, "cpu  100 0 0 100 0 0 0 0 50 0\ncpu0 1\ncpu1 1\nintr 5\n")
	if l, err := p.look(now); err != nil || l != (cpuLoad{42.5, 100, 2}) {
		t.Fatalf("%+v %v", l, err)
	}
	write(psi, "cpu  175 0 0 115 10 0 0 0 80 0\ncpu0 1\ncpu1 1\n")
	if l, err := p.look(now.Add(5 * time.Second)); err != nil || l.free != 25 {
		t.Fatalf("%+v %v", l, err)
	}
	write(psi, "cpu  275 0 0 115 10 0 0 0 80 0\ncpu0 1\ncpu1 1\n")
	if l, err := p.look(now.Add(65 * time.Second)); err != nil || l.free < 9 || l.free > 10 {
		t.Fatalf("a minute later: %+v %v", l, err)
	}
	write("some avg10=1.00\n", "cpu  1 1\ncpu0 1\n")
	if _, err := p.look(now); err == nil {
		t.Error("no avg60 is no error")
	}
}

func TestCPUSettings(t *testing.T) {
	s := DefaultCPUSettings
	const all = "busy=40,very-busy=70,spare=10,busy-after=15m,busy-for=6h,constant-after=1h,constant-for=24h"
	if s.String() != all {
		t.Error(s.String())
	}
	if err := s.Set("busy=5.5, busy-after=90s"); err != nil || s.Busy != 5.5 || s.BusyAfter != 90*time.Second || s.VeryBusy != 70 {
		t.Errorf("%+v %v", s, err)
	}
	was := s
	for _, v := range []string{"", "busy", "busy=101", "busy=-1", "busy=NaN", "busy=71", "busy-for=1", "busy-for=0s", "constant-for=169h", "other=1", "spare=20,busy=x"} {
		if err := s.Set(v); err == nil || s != was {
			t.Errorf("%q: %v, %+v", v, err, s)
		}
	}
	if err := s.Set(all); err != nil || s != DefaultCPUSettings {
		t.Errorf("%+v %v", s, err)
	}
}

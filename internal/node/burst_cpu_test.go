package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// BurstCPUs is that of a machine whose VMs all have 8 CPUs.
func (r *hookRuntime) BurstCPUs(_ context.Context, id string, most int) (int, error) {
	if r.cpus == nil {
		return 0, runtime.ErrNoLiveResize
	}
	r.cpus.mu.Lock()
	defer r.cpus.mu.Unlock()
	if r.cpus.fail != nil {
		return 0, r.cpus.fail
	}
	r.cpus.online = append(r.cpus.online, id)
	return min(most, 8), nil
}

func burstNode(t *testing.T) (*Node, *cpuMachine, *cpuLoad) {
	t.Helper()
	n, m := sharedNode(t, 2)
	load := &cpuLoad{free: 90, cpus: 16}
	n.cpus.load = func(time.Time) (cpuLoad, error) { return *load, nil }
	n.watchCPUs(t.Context(), m.now) // as it does all the time
	return n, m, load
}

func makeBurst(t *testing.T, n *Node, id string, vcpus, burst int) *proto.NodeSandbox {
	t.Helper()
	s, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, VCPUs: vcpus, BurstVCPUs: burst})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantBurst(t *testing.T, n *Node, m *cpuMachine, id string, has float64, shown int) {
	t.Helper()
	s, err := n.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.has(id); got != has || s.BurstVCPUs != shown {
		t.Fatalf("%s has %v vCPUs and says a burst of %d, want %v and %d", id, got, s.BurstVCPUs, has, shown)
	}
}

// What the node has to spare is used, until somebody needs it; then the sizes
// hold, and after that one burst at a time comes back.
func TestBurstIsWhatTheNodeHasToSpare(t *testing.T) {
	n, m, load := burstNode(t)
	if s := makeBurst(t, n, "a", 2, 6); s.BurstVCPUs != 6 {
		t.Fatalf("the answer of the create says %d", s.BurstVCPUs)
	}
	makeBurst(t, n, "b", 2, 32) // more than its VM has
	makeBurst(t, n, "plain", 2, 0)
	makeBurst(t, n, "less", 2, 1)
	wantBurst(t, n, m, "a", 6, 6)
	wantBurst(t, n, m, "b", 8, 8)
	wantBurst(t, n, m, "plain", 2, 0)
	wantBurst(t, n, m, "less", 2, 0)
	if r := entryOf(t, n, "a").room(); r.VCPUs != 2 {
		t.Errorf("a burst takes room on the node: %+v", r)
	}

	*load = cpuLoad{pressure: 50, free: 2, cpus: 16}
	m.pass(t, n, 20*time.Second)
	wantBurst(t, n, m, "a", 2, 0)
	wantBurst(t, n, m, "b", 2, 0)
	makeBurst(t, n, "late", 2, 6)
	wantBurst(t, n, m, "late", 2, 0)

	*load = cpuLoad{free: 90, cpus: 16}
	m.pass(t, n, 20*time.Second)
	if a, b := m.has("a"), m.has("b"); a+b != 8 && a+b != 10 {
		t.Fatalf("they came back at once, or none did: %v and %v", a, b)
	}
	m.pass(t, n, 2*time.Minute)
	wantBurst(t, n, m, "a", 6, 6)
	wantBurst(t, n, m, "b", 8, 8)
	wantBurst(t, n, m, "late", 2, 0) // its programs counted 2
}

// A busy node ends the bursts before anybody gets less than its size.
func TestBurstsEndBeforeSharedCPUsShrink(t *testing.T) {
	n, m, load := burstNode(t)
	m.make(t, n, "free", 2)
	m.takes("free", 2)
	makeBurst(t, n, "burst", 2, 8)
	m.takes("burst", 8)
	m.pass(t, n, 20*time.Minute)
	m.wantCPU(t, n, "free", 2, "")
	*load = cpuLoad{pressure: 90, cpus: 16}
	m.pass(t, n, time.Minute)
	wantBurst(t, n, m, "burst", 2, 0)
	m.wantCPU(t, n, "free", 2, "")
	m.pass(t, n, 3*time.Minute) // it wasn't the burst
	m.wantCPU(t, n, "free", 1, proto.CPUBusyServer)
}

// The limit of an owner that used too much holds for a burst too.
func TestNoBurstWhileItsOwnerIsLimited(t *testing.T) {
	n, m, _ := burstNode(t)
	makeBurst(t, n, "one", 1, 6)
	wantBurst(t, n, m, "one", 6, 6)
	now := time.Now()
	mustGuard(t, n, "one", proto.NodeGuard{CPU: &proto.CPUGuard{Limited: &proto.CPULimited{Since: now, Until: now.Add(time.Hour)}}})
	m.pass(t, n, 20*time.Second)
	wantBurst(t, n, m, "one", 1, 0)
	m.pass(t, n, 50*time.Minute)
	wantBurst(t, n, m, "one", 1, 0)
	m.pass(t, n, 20*time.Minute)
	wantBurst(t, n, m, "one", 6, 6)
}

// It is lost with a size of its own, and is no reason for a create to fail.
func TestBurstThatCantBe(t *testing.T) {
	n, m, _ := burstNode(t)
	m.fail = errors.New("the guest doesn't answer")
	if s := makeBurst(t, n, "a", 2, 6); s.BurstVCPUs != 0 {
		t.Fatalf("a burst of %d", s.BurstVCPUs)
	}
	m.fail = nil
	m.pass(t, n, 5*time.Minute)
	if got := m.has("a"); got != 2 {
		t.Fatalf("%v vCPUs", got)
	}

	makeBurst(t, n, "b", 2, 6)
	e := entryOf(t, n, "b")
	was := e.spec.Size()
	now := was
	now.VCPUs = 3
	e.op.Lock()
	err := n.saveLive(t.Context(), e, was, now, now, nil)
	e.op.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.pass(t, n, 5*time.Minute)
	wantBurst(t, n, m, "b", 3, 0)
}

func entryOf(t *testing.T, n *Node, id string) *entry {
	t.Helper()
	e, ok := n.get(id)
	if !ok {
		t.Fatalf("no sandbox %s", id)
	}
	return e
}

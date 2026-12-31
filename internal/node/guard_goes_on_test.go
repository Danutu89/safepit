package node

import (
	"context"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

var allGuards = proto.NodeGuard{
	NoStart: noStart.NoStart, IdlePause: freePlan.IdlePause, MaxRun: freePlan.MaxRun, CPU: &proto.CPUGuard{},
	Egress: &proto.EgressRate{BytesPerSec: 1024, BurstBytes: 1 << 20},
}

// use has a sandbox of allGuards use up a part of everything.
func use(t *testing.T, n *Node, id string) {
	t.Helper()
	later(t, n, id, 90*time.Minute)
	e, _ := n.get(id)
	e.op.Lock()
	defer e.op.Unlock()
	e.out.mu.Lock()
	e.out.left = 1000
	e.out.mu.Unlock()
	e.cpu.Long = cpuWindow{Slots: []cpuUse{{Used: time.Hour, May: time.Hour, Ran: time.Hour}}}
	e.cpu.Busy = &busyCPU{Since: time.Now(), Until: time.Now().Add(time.Hour)}
}

// goesOn checks that what use left holds on n.
func goesOn(t *testing.T, n *Node, id string) *entry {
	t.Helper()
	endsIn(t, n, id, 30*time.Minute)
	e, _ := n.get(id)
	e.op.Lock()
	defer e.op.Unlock()
	if !reflect.DeepEqual(e.guard, allGuards) {
		t.Errorf("what holds: %+v", e.guard)
	}
	if s := e.shownIdle.Load(); s == nil || *s != 1800 {
		t.Errorf("the idle pause: %v", s)
	}
	if s := e.out.saved(); s == nil || s.Left < 1000 || s.Left > 100<<10 {
		t.Errorf("the traffic: %+v", s)
	}
	if l := e.cpu.Long.Slots; len(l) != 1 || l[0].Used != time.Hour {
		t.Errorf("the CPU time: %+v", l)
	}
	return e
}

// The next process begins nothing anew, and has a say in what the one before it
// still has open.
func TestGuardsGoOnOverAHandover(t *testing.T) {
	tellEvery = 5 * time.Millisecond
	old := startKept(t, newHostDisk(t), newKeptMachine(t))
	mustCreate(t, old.Node, "sb1")
	mustGuard(t, old.Node, "sb1", allGuards)
	use(t, old.Node, "sb1")
	if err := os.WriteFile(old.guardPath("lost"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldE, _ := old.get("sb1")
	term := httptest.NewRequest("POST", "/x", nil)
	term, _ = oldE.whileOpen(term, true)

	l := handOver(t, old)
	n := l.next.Node
	if e := goesOn(t, n, "sb1"); e.cpu.Busy == nil {
		t.Error("the limit of the busy node is gone")
	}
	if _, err := os.Stat(n.guardPath("lost")); err == nil {
		t.Error("the file of a lost sandbox is still there")
	}
	before, err := os.ReadFile(n.guardPath("sb1"))
	if err != nil {
		t.Fatal(err)
	}
	oldE.op.Lock()
	oldE.guard = proto.NodeGuard{}
	err = old.saveGuard(oldE)
	oldE.op.Unlock()
	if after, _ := os.ReadFile(n.guardPath("sb1")); err != nil || string(after) != string(before) {
		t.Errorf("the old process still writes: %v", err)
	}

	oldE.called() // in a terminal that it still has
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if s, _ := n.Get("sb1"); time.Until(*s.RunEndsAt) > 119*time.Minute {
			break
		}
		if time.Now().After(end) {
			t.Fatal("what the client sends through the old process doesn't count")
		}
	}

	slower := allGuards
	slower.Egress = &proto.EgressRate{BytesPerSec: 2048, BurstBytes: 4096}
	mustGuard(t, n, "sb1", slower)
	oldE.out.mu.Lock()
	rate := *oldE.out.rate
	oldE.out.mu.Unlock()
	if rate != *slower.Egress {
		t.Errorf("the old process sends at %+v", rate)
	}
	if term.Context().Err() != nil {
		t.Fatal("the terminal was cut too early")
	}
	later(t, n, "sb1", 2*time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	if term.Context().Err() == nil {
		t.Error("the terminal in the old process outlives the run")
	}
}

// A move is no new run, needs no leave to start, and leaves nothing behind.
func TestGuardsMoveWithTheSandbox(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	mustGuard(t, p.a.Node, "sb1", allGuards)
	use(t, p.a.Node, "sb1")
	if s := p.move(t, "sb1"); s.State != proto.StateRunning || s.Error != "" {
		t.Fatalf("%+v\n%s", s, p.b.log)
	}
	if e := goesOn(t, p.b.Node, "sb1"); e.cpu.Busy != nil {
		t.Error("the limit of the other node came along")
	}
	if _, err := os.Stat(p.a.guardPath("sb1")); err == nil {
		t.Error("the node that it left still has a file")
	}
	p.b = p.b.restart(t)
	goesOn(t, p.b.Node, "sb1")

	// One that sleeps is still not started by its clients.
	if _, err := p.b.Pause(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.b.Resume(t.Context(), "sb1"); err == nil {
		t.Error("it starts without leave")
	}
}

// One that did not leave after all goes on as well.
func TestGuardsStayAfterAFailedMove(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	mustGuard(t, p.a.Node, "sb1", allGuards)
	use(t, p.a.Node, "sb1")
	p.offer(t, "sb1")
	p.out(t, "sb1")
	settle(t, p.b, "sb1", false)
	if s := settle(t, p.a, "sb1", true); s.State != proto.StateRunning || s.Error != "" {
		t.Fatalf("%+v", s)
	}
	goesOn(t, p.a.Node, "sb1")
}

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// eventually fails the test when ok stays false. The limit is long: only a
// node that never gets there reaches it.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

// A node that stops works on many sandboxes at once, never on more than
// closeParallel, and leaves none out.
func TestCloseWorksOnManySandboxesAtOnce(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	const all = 2*closeParallel + 3
	for i := range all {
		mustCreate(t, n, fmt.Sprintf("sb%d", i))
	}
	var now, most, calls atomic.Int64
	release := make(chan struct{})
	rt.onDestroy = func(context.Context, string) error {
		calls.Add(1)
		c := now.Add(1)
		for m := most.Load(); c > m && !most.CompareAndSwap(m, c); m = most.Load() {
		}
		<-release
		now.Add(-1)
		return nil
	}
	closed := make(chan error, 1)
	go func() { closed <- n.Close() }()
	var once sync.Once
	end := func() { once.Do(func() { close(release) }) }
	defer end()
	eventually(t, "the sandboxes are destroyed one after another", func() bool { return now.Load() == closeParallel })
	time.Sleep(20 * time.Millisecond) // for one too many to show
	end()
	if err := <-closed; err != nil {
		t.Error(err)
	}
	if m := most.Load(); m != closeParallel {
		t.Errorf("at most %d at once, want %d", m, closeParallel)
	}
	if c := calls.Load(); c != all || n.Count() != 0 {
		t.Errorf("%d destroys and %d sandboxes left, want %d and 0", c, n.Count(), all)
	}
}

// One sandbox whose destroy hangs or fails costs no other one its destroy, and
// Close still tells of each that failed.
func TestCloseGoesOnPastABadSandbox(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	const all = 40
	for i := range all {
		mustCreate(t, n, fmt.Sprintf("sb%d", i))
	}
	var gone atomic.Int64
	release := make(chan struct{})
	rt.onDestroy = func(_ context.Context, id string) error {
		switch id {
		case "sb7":
			<-release
		case "sb8", "sb9":
			return errors.New(id + " is stuck")
		}
		gone.Add(1)
		return nil
	}
	closed := make(chan error, 1)
	go func() { closed <- n.Close() }()
	var once sync.Once
	end := func() { once.Do(func() { close(release) }) }
	defer end()
	eventually(t, "the sandboxes wait for the one that hangs", func() bool { return gone.Load() == all-3 })
	select {
	case err := <-closed:
		t.Fatalf("Close returned before its last sandbox was gone: %v", err)
	default:
	}
	end()
	err := <-closed
	for _, want := range []string{"destroy sb8: sb8 is stuck", "destroy sb9: sb9 is stuck"} {
		if err == nil || strings.Count(err.Error(), want) != 1 {
			t.Errorf("Close says %v, want %q in it once", err, want)
		}
	}
	if gone.Load() != all-2 {
		t.Errorf("%d destroyed, want %d", gone.Load(), all-2)
	}
}

// The memory of all sandboxes that just woke is waited for at the same time,
// and nothing else waits for it: systemd kills a node that takes too long, and
// they are lost with it.
func TestCloseWaitsForAllMemoriesAtOnce(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	var waiting atomic.Int64
	n := startKept(t, d, m, func(r *keptRuntime) {
		r.onWait = func(ctx context.Context) {
			if _, stops := ctx.Deadline(); stops { // Close's own wait, not keep's
				waiting.Add(1)
			}
		}
	})
	const woken = closeParallel + 4
	for i := range woken {
		id := fmt.Sprintf("sb%d", i)
		mustCreate(t, n.Node, id)
		hibernate(t, n.Node, id)
	}
	n.rt.memory = make(chan struct{})
	for i := range woken {
		if _, err := n.Resume(t.Context(), fmt.Sprintf("sb%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	closed := make(chan error, 1)
	go func() { closed <- n.Close() }()
	var once sync.Once
	end := func() { once.Do(func() { close(n.rt.memory) }) }
	defer end()
	eventually(t, "the memories are waited for one after another", func() bool { return waiting.Load() == woken })
	end()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	next := startKept(t, n.disk, m)
	if got := next.held(); got == nil || len(*got) != woken {
		t.Errorf("the next node holds %v, want %d sandboxes; log: %s", got, woken, next.log)
	}
	if got := len(m.alive()); got != woken {
		t.Errorf("%d VMs run, want %d", got, woken)
	}
}

func TestCloseWithNoneAndOneSandbox(t *testing.T) {
	for all := range 2 {
		n, rt := newHookNode(t, Config{})
		var calls atomic.Int64
		rt.onDestroy = func(context.Context, string) error { calls.Add(1); return nil }
		for i := range all {
			mustCreate(t, n, fmt.Sprintf("sb%d", i))
		}
		if err := n.Close(); err != nil {
			t.Error(err)
		}
		if calls.Load() != int64(all) || n.Count() != 0 {
			t.Errorf("%d destroys and %d left of %d sandboxes", calls.Load(), n.Count(), all)
		}
	}
}

// Memory that comes once the node stops, before Close gets to its sandbox: the
// goroutine that waits to record the sandbox leaves that to Close.
func TestCloseKeepsASandboxWhoseMemoryJustCame(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	mustCreate(t, n.Node, "sb1")
	hibernate(t, n.Node, "sb1")
	n.rt.memory = make(chan struct{})
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	e := n.entry(t, "sb1")
	e.op.Lock() // an operation that Close waits for
	closed := make(chan error, 1)
	go func() { closed <- n.Close() }()
	eventually(t, "the node does not stop", n.isClosing)
	close(n.rt.memory)
	e.op.Unlock()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	next := startKept(t, n.disk, m)
	if got := next.held(); got == nil || strings.Join(*got, ",") != "sb1" {
		t.Errorf("the next node holds %v, want sb1; log: %s", got, next.log)
	}
}

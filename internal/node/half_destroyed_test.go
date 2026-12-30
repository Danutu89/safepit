package node

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Hibernation ends with the runtime's Destroy. One that fails after it killed
// the VM leaves a paused sandbox that can't be resumed, but has its snapshot:
// a request must get it from there, not hear that it is lost.
func TestRequestAfterHalfDoneHibernation(t *testing.T) {
	for name, resumeErr := range map[string]error{
		"runtime forgot it": runtime.ErrNotFound,
		"runtime kept it":   errors.New("the VM does not answer"),
	} {
		t.Run(name, func(t *testing.T) {
			n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
			mustCreate(t, n, "sb1")
			ctx := context.Background()
			if _, err := n.Pause(ctx, "sb1"); err != nil {
				t.Fatal(err)
			}
			rt.onDestroy = func(ctx context.Context, id string) error {
				rt.onDestroy = nil
				rt.set(id, false)
				rt.bindRuntime.Destroy(ctx, id)
				return errors.New("directory not empty")
			}
			n.reap(ctx)
			rt.onResume = func(context.Context, string) error { return resumeErr }
			got, err := n.Resume(ctx, "sb1")
			if err != nil {
				t.Fatalf("resume: %v", err)
			}
			if got.State != proto.StateRunning || !rt.isLive("sb1") {
				t.Errorf("state %s, live %v", got.State, rt.isLive("sb1"))
			}
		})
	}
}

// A node that stops closes every sandbox's proxy, which has its credentials,
// even when the runtime can't destroy the sandbox.
func TestCloseStopsTheProxyOfWhatItCannotDestroy(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	network, addr, _ := strings.Cut(n.sbx["sb1"].egressAddr, ":")
	dial := func() error {
		c, err := net.DialTimeout(network, addr, time.Second)
		if err == nil {
			c.Close()
		}
		return err
	}
	if err := dial(); err != nil {
		t.Fatal(err)
	}
	rt.onDestroy = func(context.Context, string) error { return errors.New("stuck") }
	if err := n.Close(); err == nil {
		t.Error("Close hides that a sandbox is still there")
	}
	if dial() == nil {
		t.Error("the proxy still takes connections")
	}
}

// A sandbox that starts and can't be used is destroyed. When that fails too,
// it still runs: it keeps its place on the node, and the reaper tries again
// until it is gone, even on a node that never pauses anything.
func TestFailedStartIsDestroyedInTheEnd(t *testing.T) {
	n, rt := newHookNode(t, Config{Capacity: 1, TickInterval: time.Millisecond})
	var stuck atomic.Bool
	stuck.Store(true)
	rt.onDestroy = func(context.Context, string) error {
		if stuck.Load() {
			return errors.New("stuck")
		}
		return nil
	}
	rt.dial = func(context.Context) (net.Conn, error) { return nil, errors.New("no agent") }
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1"}); err == nil {
		t.Fatal("created without an agent")
	}
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb2"}); err == nil || !strings.Contains(err.Error(), "node is full") {
		t.Errorf("another sandbox in the place of one that still runs: %v", err)
	}
	if _, err := n.Resume(ctx, "sb1"); err == nil {
		t.Error("a sandbox that failed to start was resumed")
	}
	if e := n.sbx["sb1"]; e != nil && e.proxyLn != nil {
		t.Error("its proxy still listens")
	}
	done := make(chan struct{})
	go func() { defer close(done); n.Run(ctx) }()
	defer func() { cancel(); <-done }()
	time.Sleep(10 * time.Millisecond)
	stuck.Store(false)
	for end := time.Now().Add(5 * time.Second); n.Count() > 0 || rt.isLive("sb1"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still there: %d on the node, live %v", n.Count(), rt.isLive("sb1"))
		}
	}
}

// The runtime cleans up after a start that fails. When it can't, the sandbox may
// still run: it keeps its place until the runtime lets go of it.
func TestWhatAFailedStartLeavesIsDestroyed(t *testing.T) {
	ctx := context.Background()
	for name, start := range map[string]func(*Node, *hookRuntime) error{
		"create": func(n *Node, rt *hookRuntime) error {
			_, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1"})
			return err
		},
		"fork": func(n *Node, rt *hookRuntime) error {
			mustCreate(t, n, "src")
			_, err := n.Fork(ctx, "src", "sb1")
			return err
		},
		"resume": func(n *Node, rt *hookRuntime) error {
			mustCreate(t, n, "sb1")
			hibernate(t, n, "sb1")
			_, err := n.Resume(ctx, "sb1")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
			half := func(_ context.Context, id string) error {
				if id != "sb1" {
					return nil
				}
				rt.set(id, true)
				rt.onDestroy = func(context.Context, string) error { return errors.New("stuck") }
				return errors.New("no agent")
			}
			if rt.onRestore = half; name == "create" {
				rt.onCreate = half
			}
			if err := start(n, rt); err == nil {
				t.Fatal("started")
			}
			if _, ok := n.get("sb1"); !ok {
				t.Error("its place is free while it still runs")
			}
			rt.onDestroy = nil
			n.reap(ctx)
			if rt.isLive("sb1") {
				t.Error("nobody destroyed it")
			}
			if _, ok := n.get("sb1"); ok != (name == "resume") {
				t.Errorf("on the node afterwards: %v", ok)
			}
		})
	}
}

// Deleting a sandbox is final. When the runtime can't quite do it, nobody gets
// to use what is left, and it goes without being asked again.
func TestFailedDestroyIsFinishedLater(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	ctx := context.Background()
	rt.onDestroy = func(context.Context, string) error { return errors.New("stuck") }
	if err := n.Destroy(ctx, "sb1"); err == nil {
		t.Fatal("Destroy hides that the sandbox is still there")
	}
	if got, err := n.Get("sb1"); err != nil || got.State != proto.StateError {
		t.Errorf("get: %+v, %v", got, err)
	}
	if _, err := n.acquire(ctx, "sb1"); err == nil {
		t.Error("a request reached a sandbox that was deleted")
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err == nil {
		t.Error("a sandbox that was deleted lives on in a fork")
	}
	if err := n.SetEgress("sb1", proto.EgressPolicy{}); err == nil {
		t.Error("a sandbox that was deleted took a new policy")
	}
	rt.onDestroy = nil
	n.reap(ctx)
	if n.Count() != 0 || rt.isLive("sb1") {
		t.Errorf("%d on the node, live %v", n.Count(), rt.isLive("sb1"))
	}
}

// The id of a deleted sandbox is free once nothing of it is left: what cleans
// up after it, or after a fork that failed, must not find the files of the next
// one.
func TestIDIsFreeAfterTheCleanup(t *testing.T) {
	ctx := context.Background()
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "src")
	taken := func(when string) {
		if _, err := n.Fork(ctx, "src", "sb1"); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("%s, another sandbox took its id: %v", when, err)
		}
		if _, err := n.Get("sb1"); err == nil {
			t.Errorf("%s, it is still shown", when)
		}
		for _, s := range n.List() {
			if s.ID == "sb1" {
				t.Errorf("%s, it is still listed", when)
			}
		}
	}
	var calls int
	hook := &deleteHookStore{Disk: n.cfg.Snapshots.(ctxStore).SnapshotStore.(*snapshot.Disk)}
	n.cfg.Snapshots, n.forks = hook, hook // one store, as without a bucket
	arm := func(when string) {
		calls = 0
		hook.onDelete = func(string) {
			hook.onDelete = nil
			calls++
			taken(when)
		}
	}

	if _, err := n.Fork(ctx, "src", "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.cfg.Snapshots.Put(ctx, "sandboxes/sb1/hibernate/mem", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	arm("while a sandbox is deleted")
	if err := n.Destroy(ctx, "sb1"); err != nil || calls != 1 {
		t.Fatalf("destroy: %v, %d deletes", err, calls)
	}

	rt.onRestore = func(context.Context, string) error { return errors.New("no") }
	arm("while a failed fork is cleaned up")
	if _, err := n.Fork(ctx, "src", "sb1"); err == nil || calls != 1 {
		t.Fatalf("fork: %v, %d deletes", err, calls)
	}
	res, err := n.SnapshotForFork(ctx, "src", "sb1")
	if err != nil {
		t.Fatal(err)
	}
	arm("while a failed restore is cleaned up")
	if _, err := n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{ID: "sb1", ManifestPrefix: res.ManifestPrefix}); err == nil || calls != 1 {
		t.Fatalf("restore: %v, %d deletes", err, calls)
	}
	if n.Count() != 1 {
		t.Errorf("%d sandboxes, want 1", n.Count())
	}
}

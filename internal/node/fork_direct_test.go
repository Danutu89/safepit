package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// forkRuntime copies sandboxes by itself.
type forkRuntime struct {
	*hookRuntime
	fork func(ctx context.Context, id string, spec runtime.Spec, done func()) error
}

func (r *forkRuntime) Fork(ctx context.Context, id string, spec runtime.Spec, done func()) (*runtime.Instance, error) {
	defer done()
	if err := r.fork(ctx, id, spec, done); err != nil {
		return nil, err
	}
	return r.Create(ctx, spec)
}

func TestForkByTheRuntime(t *testing.T) {
	ctx := context.Background()
	n, hooks := newHookNode(t, Config{})
	rt := &forkRuntime{hookRuntime: hooks}
	n.cfg.Runtime = rt
	mustCreate(t, n, "sb1")
	hooks.onSnapshot = func(context.Context, string, string) error { return errors.New("the store is not needed") }

	rt.fork = func(ctx context.Context, id string, spec runtime.Spec, done func()) error {
		if id != "sb1" || spec.ID != "sb2" || spec.EgressAddr == "" || spec.EgressAddr == n.sbx["sb1"].egressAddr {
			t.Errorf("fork of %s: %+v", id, spec)
		}
		src := n.sbx["sb1"]
		if src.op.TryLock() {
			t.Error("the source can change while it is copied")
			src.op.Unlock()
		}
		done()
		// The rest is up to the copy: the source answers again.
		got := make(chan error, 1)
		go func() { _, err := n.Pause(ctx, "sb1"); got <- err }()
		select {
		case err := <-got:
			return err
		case <-time.After(5 * time.Second):
			return errors.New("the source is held until its fork runs")
		}
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	if !hooks.isLive("sb2") {
		t.Error("the fork does not run")
	}

	rt.fork = func(context.Context, string, runtime.Spec, func()) error { return errors.New("no") }
	if _, err := n.Fork(ctx, "sb1", "sb3"); err == nil {
		t.Fatal("a fork that failed is there")
	}
	if _, ok := n.get("sb3"); ok {
		t.Error("a failed fork is still known")
	}
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Errorf("the source after a failed fork: %v", err)
	}
	if got := blobs(t, n, "sandboxes/"); len(got) != 0 {
		t.Errorf("left in the store: %v", got)
	}
}

// A hibernated sandbox has no VM to copy: its fork is made from the snapshot.
func TestForkOfHibernatedSandboxUsesTheStore(t *testing.T) {
	ctx := context.Background()
	n, hooks := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	n.cfg.Runtime = &forkRuntime{hooks, func(context.Context, string, runtime.Spec, func()) error {
		return errors.New("there is nothing to copy")
	}}
	mustCreate(t, n, "sb1")
	hibernate(t, n, "sb1")
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
}

// A copy has the size of its source, on this node or on another.
func TestCopiesKeepTheSize(t *testing.T) {
	ctx := t.Context()
	n, rt := newHookNode(t, Config{})
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", VCPUs: 3, MemoryMiB: 700, DiskMiB: 9000}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	snap, err := n.SnapshotForFork(ctx, "sb1", "sb3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{
		ID: "sb3", ManifestPrefix: snap.ManifestPrefix, VCPUs: snap.VCPUs, MemoryMiB: snap.MemoryMiB, DiskMiB: snap.DiskMiB,
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		if s := rt.spec(id); s.VCPUs != 3 || s.MemoryMiB != 700 || s.DiskMiB != 9000 {
			t.Errorf("%s: %d vCPU, %d MiB, disk %d MiB", id, s.VCPUs, s.MemoryMiB, s.DiskMiB)
		}
	}
}

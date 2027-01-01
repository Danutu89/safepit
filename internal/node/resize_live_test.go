//go:build linux

package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// liveRuntime is a resizeRuntime whose VMs have up to 2 vCPUs, or 1 on a machine
// with no more, and from 512 to 2048 MiB without a restart.
type liveRuntime struct {
	*resizeRuntime
	cpuErr, memErr error
	did            []string // under dmu
	during         func()   // called during a change of the memory
}

func (r *liveRuntime) note(what string, id string, to int) {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	r.did = append(r.did, fmt.Sprintf("%s %s %d", id, what, to))
}

func (r *liveRuntime) ResizeCPUs(_ context.Context, id string, vcpus int) error {
	if vcpus > 2 {
		return runtime.ErrNoLiveResize
	}
	if r.cpuErr != nil {
		return r.cpuErr
	}
	r.note("vcpus", id, vcpus)
	return nil
}

func (r *liveRuntime) ResizeMemory(_ context.Context, id string, mib int) error {
	if mib < 512 || mib > 2048 {
		return runtime.ErrNoLiveResize
	}
	if r.memErr != nil {
		return r.memErr
	}
	if r.during != nil {
		r.during()
	}
	r.note("memory", id, mib)
	return nil
}

func (r *liveRuntime) took() []string {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	did := r.did
	r.did = nil
	return did
}

func newLiveNode(t *testing.T, cfg Config) (*Node, *liveRuntime) {
	t.Helper()
	rt := &liveRuntime{resizeRuntime: newResizeRuntime(t)}
	return newResizeNodeOn(t, 100, cfg, rt), rt
}

func TestResizeWithoutARestart(t *testing.T) {
	n, rt := newLiveNode(t, Config{})
	// Asked for a restart or not: there is none.
	for i, tc := range []struct {
		req  proto.ResizeRequest
		want proto.Size
		did  []string
	}{
		{proto.ResizeRequest{MemoryMiB: 1024}, size(1, 1024, 4096), []string{"sb1 memory 1024"}},
		{proto.ResizeRequest{MemoryMiB: 2048, DiskMiB: 8192, Restart: true}, size(1, 2048, 8192), []string{"sb1 memory 2048"}},
		{proto.ResizeRequest{MemoryMiB: 512, Restart: true}, size(1, 512, 8192), []string{"sb1 memory 512"}},
	} {
		s, err := n.Resize(t.Context(), "sb1", tc.req)
		if err != nil {
			t.Fatal(err)
		}
		if tc.req.Restart {
			// Who asked for one waits for the end of it.
			if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone || r.Kind != proto.RebuildResize {
				t.Fatalf("%d: %+v", i, r)
			}
			if s, err = n.Get("sb1"); err != nil {
				t.Fatal(err)
			}
		}
		wantSize(t, s, tc.want, nil)
		if got := rt.took(); !slices.Equal(got, tc.did) {
			t.Fatalf("%d: did %q, want %q", i, got, tc.did)
		}
		if got := rt.ids(); !slices.Equal(got, []string{"sb1"}) {
			t.Fatalf("%d: something started: %v", i, got)
		}
	}
	e, err := n.lock("sb1")
	if err != nil {
		t.Fatal(err)
	}
	defer e.op.Unlock()
	if e.growing.Load() != nil {
		t.Fatal("a place on the node is still held")
	}
}

// Each VM of before, and each size that is too much for one, goes as ever.
func TestResizeThatNeedsARestartAfterAll(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(*liveRuntime)
		req    proto.ResizeRequest
		did    []string
		now    proto.Size // before the restart
		want   proto.Size
	}{
		"more than the VM can have": {nil, proto.ResizeRequest{MemoryMiB: 4096}, nil, size(1, 512, 4096), size(1, 4096, 4096)},
		"less than it booted with":  {nil, proto.ResizeRequest{MemoryMiB: 256}, nil, size(1, 512, 4096), size(1, 256, 4096)},
		"a VM of before": {func(r *liveRuntime) { r.memErr = runtime.ErrNoLiveResize }, proto.ResizeRequest{MemoryMiB: 1024}, nil,
			size(1, 512, 4096), size(1, 1024, 4096)},
		"a guest that does not do it": {func(r *liveRuntime) { r.memErr = errors.New("the guest has 0 MiB") }, proto.ResizeRequest{MemoryMiB: 1024}, nil,
			size(1, 512, 4096), size(1, 1024, 4096)},
	} {
		t.Run(name, func(t *testing.T) {
			n, rt := newLiveNode(t, Config{})
			put(t, rt.root("sb1"), "home/dev/data", "data", 0o600)
			if tc.breaks != nil {
				tc.breaks(rt)
			}
			s, err := n.Resize(t.Context(), "sb1", tc.req)
			if err != nil {
				t.Fatal(err)
			}
			wantSize(t, s, tc.now, &tc.want)
			if got := rt.took(); !slices.Equal(got, tc.did) {
				t.Fatalf("did %q, want %q", got, tc.did)
			}
			if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{Restart: true}); err != nil {
				t.Fatal(err)
			}
			if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
				t.Fatalf("%+v", r)
			}
			if s, err = n.Get("sb1"); err != nil {
				t.Fatal(err)
			}
			wantSize(t, s, tc.want, nil)
			if got := rt.ids(); !slices.Equal(got, []string{"sb1-b"}) || text(rt.root("sb1-b"), "home/dev/data") != "data" {
				t.Fatalf("it was not restarted on its disk: %v", got)
			}
		})
	}
}

func TestResizeOfASmallerDiskIsOneRestart(t *testing.T) {
	n, rt := newLiveNode(t, Config{})
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1024, DiskMiB: 2048, Restart: true}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if got := rt.took(); got != nil || rt.spec("sb1-b").Size() != size(1, 1024, 2048) {
		t.Fatalf("did %q first, then started %+v", got, rt.spec("sb1-b").Size())
	}
	// Without one the memory is there at once, and the disk waits.
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 2048, DiskMiB: 1024})
	if err != nil {
		t.Fatal(err)
	}
	next := size(1, 2048, 1024)
	wantSize(t, s, size(1, 2048, 2048), &next)
}

// A paused sandbox stays paused: its size waits.
func TestResizeOfAPausedOneWaits(t *testing.T) {
	n, rt := newLiveNode(t, Config{})
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1024})
	if err != nil {
		t.Fatal(err)
	}
	next := size(1, 1024, 4096)
	wantSize(t, s, size(1, 512, 4096), &next)
	if got := rt.took(); got != nil || s.State != proto.StatePaused {
		t.Fatalf("did %q, now %s", got, s.State)
	}
	// Once it runs, a restart is not needed for it either.
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{Restart: true}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if s, err = n.Get("sb1"); err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, next, nil)
	if got := rt.took(); !slices.Equal(got, []string{"sb1 memory 1024"}) {
		t.Fatalf("did %q", got)
	}
}

func TestResizeWhileItRunsHoldsItsPlace(t *testing.T) {
	n, rt := newLiveNode(t, Config{})
	e, err := n.lock("sb1")
	if err != nil {
		t.Fatal(err)
	}
	e.op.Unlock()
	var held proto.Room
	rt.during = func() { held = e.room() }
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 2048}); err != nil {
		t.Fatal(err)
	}
	if want := proto.RoomOf(1, 2048); held != want {
		t.Fatalf("while it grew the node counted %+v, want %+v", held, want)
	}
}

// A size that the node could not write down is not kept: the next process of the
// node would take the sandbox for a smaller one.
func TestResizeThatIsNotSavedIsUndone(t *testing.T) {
	n, rt := newLiveNode(t, Config{StateDir: t.TempDir()})
	e, err := n.lock("sb1")
	if err != nil {
		t.Fatal(err)
	}
	e.recorded = true // and the directory for its record is a file
	if err := errors.Join(os.RemoveAll(n.cfg.StateDir), os.WriteFile(n.cfg.StateDir, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	e.op.Unlock()
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1024}); err == nil {
		t.Fatal("it was saved")
	}
	if got := rt.took(); !slices.Equal(got, []string{"sb1 memory 1024", "sb1 memory 512"}) {
		t.Fatalf("did %q", got)
	}
	s, err := n.Get("sb1")
	if err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, size(1, 512, 4096), nil)
}

var _ runtime.LiveResizer = (*liveRuntime)(nil)

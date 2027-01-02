package node

import (
	"context"
	"errors"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// liveResizeTimeout is for all of it. Each step has a limit of its own, and what
// takes this long is undone.
const liveResizeTimeout = 2 * time.Minute

// resizeLive gives a sandbox that runs the vCPUs and the memory of next, as far as
// its VM can have them without a restart. It returns the size that the sandbox has
// then, which the caller saves before it calls held: until then its place on this
// node is the larger one. What didn't work is no error: a restart does it. Caller
// holds e.op.
func (n *Node) resizeLive(ctx context.Context, e *entry, next proto.Size) (now proto.Size, held func()) {
	now, held = e.spec.Size(), func() {}
	rt, ok := n.cfg.Runtime.(runtime.LiveResizer)
	if !ok || e.state.get() != proto.StateRunning || now.VCPUs == next.VCPUs && now.MemoryMiB == next.MemoryMiB {
		return now, held
	}
	done, err := n.roomToGrow(e, next)
	if err != nil {
		return now, held // it waits, as a size does that needs a restart
	}
	// Not left half way when the client goes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveResizeTimeout)
	defer cancel()
	try := func(what string, has *int, to int, do func(context.Context, string, int) error) {
		if *has == to {
			return
		}
		err := do(ctx, e.vm(), to)
		switch {
		case err == nil:
			n.log.InfoContext(ctx, "sandbox resized while it runs", "sandbox", e.id, "what", what, "from", *has, "to", to)
			*has = to
		case !errors.Is(err, runtime.ErrNoLiveResize):
			n.log.WarnContext(ctx, "a sandbox was not resized while it runs: it needs a restart for that", "sandbox", e.id, "what", what, "from", *has, "to", to, "err", err)
		}
	}
	try("memory_mib", &now.MemoryMiB, next.MemoryMiB, rt.ResizeMemory)
	try("vcpus", &now.VCPUs, next.VCPUs, rt.ResizeCPUs)
	return now, done
}

// saveLive keeps that e, which had the size was, now has another one, that it
// starts in the size start next time, and what it gets back later, if anything.
// When that can't be kept, e gets its vCPUs and memory back. Caller holds e.op.
func (n *Node) saveLive(ctx context.Context, e *entry, was, now, start proto.Size, back *proto.SizeRevert) error {
	spec := e.spec.Resized(now)
	if now.VCPUs != was.VCPUs {
		e.endBurst(&spec)
	}
	if back != nil && (back.VCPUs != now.VCPUs || back.MemoryMiB != now.MemoryMiB) {
		spec.Revert = back
	}
	if err := n.saveSpec(e, waitsFor(spec, start)); err != nil {
		n.undoLive(ctx, e, was, now)
		return err
	}
	e.reverting = revertWatch{}
	if now.VCPUs != was.VCPUs {
		n.holdCPU(ctx, e, time.Now()) // it may have to share them
	}
	return nil
}

func (n *Node) undoLive(ctx context.Context, e *entry, was, now proto.Size) {
	rt, ok := n.cfg.Runtime.(runtime.LiveResizer)
	if !ok || now.VCPUs == was.VCPUs && now.MemoryMiB == was.MemoryMiB {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveResizeTimeout)
	defer cancel()
	var errs []error
	if now.MemoryMiB != was.MemoryMiB {
		errs = append(errs, rt.ResizeMemory(ctx, e.vm(), was.MemoryMiB))
	}
	if now.VCPUs != was.VCPUs {
		errs = append(errs, rt.ResizeCPUs(ctx, e.vm(), was.VCPUs))
	}
	if err := errors.Join(errs...); err != nil {
		n.log.ErrorContext(ctx, "a sandbox runs in another size than the node has on record", "sandbox", e.id, "record", was, "err", err)
	}
}

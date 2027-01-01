package node

import (
	"context"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A sandbox may be made larger for a while (ResizeRequest.RevertAfterSec): for a
// build, mostly. Spec.Revert has the vCPUs and the memory that it gets back, and
// from when on. Its programs go on through both, so only what its VM can do while
// it runs is done like this.
//
// Time alone doesn't say that the build is over. From then on the reaper looks at
// the sandbox, and only takes back what it didn't need for revertQuiet: its CPUs
// have little to do, its memory fits, and no command is waited for. What can't be
// taken back then is tried again later, for as long as it takes.
//
// A start from the disk is always one in its own size (startSize). So is a pause
// for being idle: nothing runs, so there is nothing to wait for.

const (
	// revertLook is how far apart the looks at a sandbox are, once it is time, and
	// revertQuiet for how long each of them has to find that it needs no more.
	revertLook  = 10 * time.Second
	revertQuiet = time.Minute
	// revertBusy is the share of its vCPUs from which on it still needs them.
	revertBusy = 0.3
	// revertPause is how long to wait after a guest didn't give it back. It doubles
	// each time, up to maxRevertPause.
	revertPause    = time.Minute
	maxRevertPause = 10 * time.Minute
)

// revertWatch is what the reaper saw of a sandbox that is to shrink. After a start
// of the node it begins again. Under entry.op.
type revertWatch struct {
	look  time.Time // when to look next
	quiet time.Time // since when it needs no more; zero: it does, or nobody knows
	at    time.Time // of the last count
	used  time.Duration
	pause time.Duration // after the last try
	again time.Time     // the next one
}

var (
	errNeedsRestart = conflictError("this sandbox can get that size only with a restart, and with revert_after_sec its programs go on, so nothing was changed. " +
		"Either its server doesn't resize sandboxes that run (sp server --live-resize-vcpus-max, --live-resize-memory-max), or it was started before the server did, or it was started too small for that much. " +
		"Without revert_after_sec and with restart it gets that size for good")
	errNotLarger      = conflictError("revert_after_sec is for a larger size: this one has fewer vCPUs, less memory or a smaller disk than the sandbox has of its own")
	errNothingReverts = conflictError("revert_after_sec alone moves the time at which a sandbox gets its own size back, and this one has it: send the size too")
)

// startSize is the size that a sandbox of s gets when it starts from its disk.
func startSize(s runtime.Spec) proto.Size {
	if s.Next != nil {
		return *s.Next
	}
	return ownSize(s)
}

// ownSize is the size of s without what it has only for a while.
func ownSize(s runtime.Spec) proto.Size {
	size := s.Size()
	if r := s.Revert; r != nil {
		size.VCPUs, size.MemoryMiB = r.VCPUs, r.MemoryMiB
	}
	return size
}

// waitsFor is s that starts in the size start next time.
func waitsFor(s runtime.Spec, start proto.Size) runtime.Spec {
	if s.Next = nil; start != ownSize(s) {
		s.Next = &start
	}
	return s
}

// asked is with the sizes that a request names.
func asked(size proto.Size, req proto.ResizeRequest) proto.Size {
	for _, f := range []struct {
		to   *int
		want int
	}{{&size.VCPUs, req.VCPUs}, {&size.MemoryMiB, req.MemoryMiB}, {&size.DiskMiB, req.DiskMiB}} {
		if f.want != 0 {
			*f.to = f.want
		}
	}
	return size
}

// aim says what req makes of a sandbox of s: the size to, which it gets now as far
// as that goes without a restart, the one that it starts in next time, and what it
// gets back later.
func aim(s runtime.Spec, req proto.ResizeRequest, now time.Time) (to, start proto.Size, back *proto.SizeRevert, err error) {
	has := s.Size()
	to, start, back = has, startSize(s), s.Revert
	sized := req.VCPUs != 0 || req.MemoryMiB != 0
	switch {
	case req.RevertAfterSec != 0:
		if !sized && back == nil {
			return to, start, nil, errNothingReverts
		}
		own := ownSize(s)
		to = asked(has, req)
		if to.VCPUs < own.VCPUs || to.MemoryMiB < own.MemoryMiB || to.DiskMiB < has.DiskMiB {
			return to, start, nil, errNotLarger
		}
		// The disk is for good.
		start = asked(start, proto.ResizeRequest{DiskMiB: req.DiskMiB})
		back = &proto.SizeRevert{VCPUs: own.VCPUs, MemoryMiB: own.MemoryMiB, At: now.Add(time.Duration(req.RevertAfterSec) * time.Second).UTC()}
	case back == nil || req.Restart && !sized:
		start = asked(start, req)
		to = start
	case sized: // for good, all that it has
		has.DiskMiB = start.DiskMiB
		to = asked(has, req)
		start, back = to, nil
	default: // the disk alone
		start = asked(start, req)
		to.DiskMiB = start.DiskMiB
	}
	return to, start, back, nil
}

// tellSize tells the gateway that e has another size than was. Caller holds e.op.
func (n *Node) tellSize(ctx context.Context, e *entry, was proto.Size, reason string) {
	if now := e.spec.Size(); now != was {
		n.queue(ctx, e, proto.NodeEvent{Type: proto.EventSandboxResized, Reason: reason, At: time.Now().UTC(), Size: &now})
	}
}

// tendRevert is the reaper's part for a sandbox that is larger for a while. Caller
// holds e.op, and e runs.
func (n *Node) tendRevert(ctx context.Context, e *entry, now time.Time) {
	r, w := e.spec.Revert, &e.reverting
	if r == nil || now.Before(r.At) || now.Before(w.look) || now.Before(w.again) {
		return
	}
	w.look = now.Add(revertLook)
	since, waits := n.needsNoMore(ctx, e, now)
	if ctx.Err() != nil {
		return
	}
	e.showRevert(waits)
	if since.IsZero() {
		w.quiet = time.Time{}
		return
	}
	if w.quiet.IsZero() {
		w.quiet = since
	}
	if now.Sub(w.quiet) >= revertQuiet {
		n.revert(ctx, e, now)
	}
}

// needsNoMore looks whether e would do with its own size, and since when: zero for
// one that doesn't, with what it waits for, and for one of which that is not known.
func (n *Node) needsNoMore(ctx context.Context, e *entry, now time.Time) (since time.Time, waits string) {
	r, w := e.spec.Revert, &e.reverting
	lim, ok := n.cfg.Runtime.(runtime.CPULimiter)
	if !ok {
		return since, proto.RevertWaitsCPU
	}
	// Not by cpuSince, whose count is that of the limits for shared CPUs.
	was, before := w.at, w.used
	used, err := lim.CPUUsed(e.vm())
	if err != nil {
		w.at = time.Time{}
		n.log.Warn("a sandbox stays larger: the CPU time that it takes is not known", "sandbox", e.id, "err", err)
		return since, proto.RevertWaitsCPU
	}
	w.at, w.used = now, used
	if was.IsZero() || used < before || !now.After(was) { // the first look
		return since, ""
	}
	has := float64(e.ownCPUs())
	if l := e.cpuLimit(now); l != nil {
		has = l.VCPUs // it can't use more, however much it needs
	}
	if load := float64(used-before) / float64(now.Sub(was)); load >= min(has*revertBusy, float64(r.VCPUs)) {
		return since, proto.RevertWaitsCPU
	}
	sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	st, err := e.guestCli.Status(sctx)
	cancel()
	switch {
	case err != nil:
		return since, ""
	case st.InFlight > 0:
		return since, proto.RevertWaitsCommand
	case !fitsMemory(st, r.MemoryMiB):
		return since, proto.RevertWaitsMemory
	}
	return was, ""
}

// fitsMemory reports whether what a guest uses leaves something free of this much
// memory. One that is too old to say what it uses is asked to give it back, which
// it then may not do.
func fitsMemory(st proto.GuestStatus, mib int) bool {
	return st.MemoryMiB == 0 || st.MemoryUsedMiB+max(mib/10, 128) <= mib
}

// revertIdle gives e its own size back before it is paused for being idle: it
// wakes faster then, and where there is less room. Caller holds e.op, and the
// guest has just said st.
func (n *Node) revertIdle(ctx context.Context, e *entry, st proto.GuestStatus, now time.Time) {
	if r := e.spec.Revert; r != nil && !now.Before(e.reverting.again) && fitsMemory(st, r.MemoryMiB) {
		n.revert(ctx, e, now)
	}
}

// revert gives e its own size back, as far as its guest lets it. Caller holds e.op,
// and e runs.
func (n *Node) revert(ctx context.Context, e *entry, now time.Time) {
	r, was := e.spec.Revert, e.spec.Size()
	size, held := n.resizeLive(ctx, e, ownSize(e.spec))
	defer held()
	if size == ownSize(e.spec) {
		r = nil
	}
	w := e.reverting
	if err := n.saveLive(ctx, e, was, size, startSize(e.spec), r); err != nil {
		n.log.Error("a sandbox did not get its own size back", "sandbox", e.id, "err", err)
		r = e.spec.Revert
	}
	n.tellSize(ctx, e, was, proto.ResizedRevert)
	if r == nil {
		n.log.Info("a sandbox has its own size again", "sandbox", e.id, "vcpus", size.VCPUs, "memory_mib", size.MemoryMiB)
		return
	}
	w.pause = min(max(2*w.pause, revertPause), maxRevertPause)
	w.again, w.quiet = now.Add(w.pause), time.Time{}
	e.reverting = w
	waits := proto.RevertWaitsMemory
	if size.MemoryMiB == r.MemoryMiB {
		waits = proto.RevertWaitsCPU
	}
	e.showRevert(waits)
}

// showRevert has readers see what a sandbox waits for, "" for nothing.
func (e *entry) showRevert(waits string) {
	s := e.sizes.Load()
	if s == nil || s.revert == nil || s.revert.WaitsFor == waits {
		return
	}
	is, r := *s, *s.revert
	r.WaitsFor = waits
	is.revert = &r
	e.sizes.Store(&is)
}

package node

import (
	"context"
	"errors"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A sandbox may use more vCPUs than its size while the node has CPU time to spare
// (NodeCreateRequest.BurstVCPUs). Its guest has them online before anything runs
// in it, since most programs count the CPUs once, when they start, and keeps them.
// What changes is how much time they get:
//
//   - When several want the same CPU, the kernel shares it by the sizes of the
//     sandboxes (cpu.weight), so a burst is made of what the others leave.
//   - When programs wait for a CPU all the same, every burst of the node ends, and
//     they come back one at a time once there is room. That is before the node
//     takes vCPUs from anybody's own size (shared_cpu.go).
//
// A burst is no part of the size: it takes no room on the node and isn't counted
// in usage.

// burstCalm is how long after the end of the bursts the node waits before it takes
// how busy the machine is for the doing of others: that is the average of a minute.
const burstCalm = 2 * time.Minute

// startBurst lets e use up to most vCPUs, if the node has them to spare now. One
// that gets none runs in its size. Caller holds e.op, and nothing runs in e yet.
func (n *Node) startBurst(ctx context.Context, e *entry, most int) {
	rt, ok := n.cfg.Runtime.(runtime.CPUBurster)
	if !ok || most <= e.ownCPUs() {
		return
	}
	load := n.cpus.last.Load()
	if load == nil || !load.room(n.cfg.SharedCPU, float64(most-e.ownCPUs())) {
		return
	}
	got, err := rt.BurstCPUs(ctx, e.vm(), most)
	if err != nil {
		if !errors.Is(err, runtime.ErrNoLiveResize) {
			n.log.WarnContext(ctx, "a sandbox doesn't get more vCPUs than its size", "sandbox", e.id, "err", err)
		}
		return
	}
	if got <= e.ownCPUs() {
		return
	}
	spec := e.spec
	spec.BurstVCPUs = got
	e.setSpec(spec)
	e.burst.Store(int32(got))
	if err := n.limitVM(e, time.Now()); err != nil { // logged; the next look tries again
		e.burst.Store(0)
	}
}

// endBurst is for a sandbox that gets another size.
func (e *entry) endBurst(spec *runtime.Spec) {
	spec.BurstVCPUs = 0
	e.burst.Store(0)
}

// bursting reports whether a sandbox of es uses more than its size now.
func bursting(es []*entry) bool {
	for _, e := range es {
		if e.burst.Load() != 0 && e.state.get() == proto.StateRunning {
			return true
		}
	}
	return false
}

// cpuHeld reports whether something keeps e from all of its own vCPUs, or would
// if it had more than one. Caller holds e.op.
func (e *entry) cpuHeld(now time.Time) bool {
	g, b := e.guard.CPU, e.cpu.Busy
	return g != nil && (g.Limited != nil && now.Before(g.Limited.Until) || b != nil && now.Before(b.Until))
}

// lookAtBurst ends the burst of e, or gives it back. Caller holds e.op.
func (n *Node) lookAtBurst(ctx context.Context, e *entry, now time.Time, load cpuLoad) {
	w, s, most := &n.cpus, n.cfg.SharedCPU, e.spec.BurstVCPUs
	busy, _ := load.busy(s)
	may := !busy && e.state.get() == proto.StateRunning && !e.cpuHeld(now)
	switch on := e.burst.Load() != 0; {
	case on && !may:
		e.burst.Store(0)
	case !on && may && !now.Before(w.burstAt) && load.room(s, float64(most-e.ownCPUs())):
		// One at a time, as with what a busy node took.
		e.burst.Store(int32(most))
		w.burstAt = now.Add(s.BusyAfter / cpuSlots)
	}
	n.holdCPU(ctx, e, now)
}

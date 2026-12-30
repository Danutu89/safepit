package node

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// errSuspended refuses whatever would start a sandbox of a suspended owner. The
// gateway refuses it first; this is for what was already on its way.
var errSuspended = errors.New("the owner of the sandbox is suspended")

// suspendedMark begins the paused_by of a record whose sandbox is suspended:
// then since when, and who had paused it before. A node from before suspensions
// takes the whole for a reason that it doesn't know, and wakes the sandbox on
// the next call; a field of its own would make it refuse the record.
const suspendedMark = "suspended/"

// recordedPause is what a record says about the pause of e. Caller holds e.op.
func (e *entry) recordedPause() string {
	if e.suspendedAt.IsZero() {
		return e.pausedBy
	}
	return suspendedMark + strconv.FormatInt(e.suspendedAt.UnixNano(), 10) + "/" + e.pausedBy
}

// takePause is the reverse, for the only one that knows e.
func (e *entry) takePause(recorded string) {
	if rest, ok := strings.CutPrefix(recorded, suspendedMark); ok {
		at, by, _ := strings.Cut(rest, "/")
		if ns, err := strconv.ParseInt(at, 10, 64); err == nil {
			e.suspendedAt = time.Unix(0, ns)
		} else { // rather asleep for somebody to look at than awake
			e.suspendedAt = time.Now()
		}
		recorded = by
	}
	e.setPausedBy(recorded)
}

// Suspend pauses a sandbox so that nothing starts it but Unsuspend: no call, no
// client's resume, no copy. It keeps who had paused it before.
func (n *Node) Suspend(ctx context.Context, id string) (*proto.NodeSandbox, error) {
	n.stopRestartOf(id)
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if e.suspendedAt.IsZero() {
		n.trimForPause(ctx, e)
		e.suspendedAt = time.Now()
	}
	e.setPausedBy(e.pausedBy) // shows it
	if err := n.pauseSuspended(ctx, e); err != nil {
		return nil, err
	}
	if err := n.recordPause(e); err != nil {
		return nil, err
	}
	return n.view(e), nil
}

// pauseSuspended pauses e if it runs. Caller holds e.op.
func (n *Node) pauseSuspended(ctx context.Context, e *entry) error {
	parked := e.parkService()
	if e.state.get() != proto.StateRunning && !parked {
		return nil
	}
	if err := n.pauseLocked(ctx, e); err != nil {
		return err
	}
	if e.pausedBy == "" {
		e.setPausedBy(proto.PausedByIdle) // what it is when the suspension ends
	}
	n.tell(ctx, e, proto.EventSandboxPaused, proto.PausedBySuspension)
	return nil
}

// Unsuspend lets the next call wake the sandbox, or a client's resume the one
// that a client had paused. For its idle times the suspension didn't happen.
func (n *Node) Unsuspend(ctx context.Context, id string) (*proto.NodeSandbox, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if e.suspendedAt.IsZero() {
		return n.view(e), nil
	}
	since := e.suspendedAt
	took := max(time.Since(since), 0)
	active, busy := e.lastActive.Load(), e.busyAt.Load()
	e.suspendedAt = time.Time{}
	e.setPausedBy(e.pausedBy)
	e.lastActive.Store(active + took.Nanoseconds())
	if busy != 0 {
		e.busyAt.Store(busy + took.Nanoseconds())
	}
	if err := n.recordPause(e); err != nil {
		e.suspendedAt = since
		e.setPausedBy(e.pausedBy)
		e.lastActive.Store(active)
		e.busyAt.Store(busy)
		return nil, err
	}
	return n.view(e), nil
}

// recordPause writes down who paused e, for the next process. Caller holds e.op.
func (n *Node) recordPause(e *entry) error {
	if e.service != nil {
		if err := n.saveService(e); err != nil {
			return err
		}
	}
	if e.recorded {
		if err := n.record(e, e.policy, e.spec); err != nil {
			return err
		}
	}
	n.keep(e)
	return nil
}

// noteStored finds out what the snapshot of a hibernated sandbox takes in the
// store. Caller holds e.op.
func (n *Node) noteStored(ctx context.Context, e *entry) {
	size, err := snapshot.StoredSize(ctx, n.cfg.Snapshots, hibernatePrefix(e.id))
	if err != nil {
		n.log.Warn("the size of a hibernated sandbox is not known", "sandbox", e.id, "err", err)
		e.stored.Store(0) // not that of an earlier snapshot; the reaper asks again
		return
	}
	e.stored.Store(size)
}

// storedBytes is what each hibernated sandbox takes in the store.
func (n *Node) storedBytes() map[string]int64 {
	n.mu.Lock()
	all := maps.Clone(n.sbx)
	n.mu.Unlock()
	out := map[string]int64{} // never nil: that would mean "can't say"
	for id, e := range all {
		if size := e.stored.Load(); size > 0 && e.state.get() == proto.StateHibernated {
			out[id] = size
		}
	}
	return out
}

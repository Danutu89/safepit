package node

import (
	"context"
	"errors"

	"github.com/Danutu89/safepit/internal/proto"
)

// errPausedByUser refuses a call to a sandbox that a client paused.
var errPausedByUser = errors.New("the sandbox was paused by a client and stays paused until it is resumed (POST /v1/sandboxes/{id}/resume)")

// setPausedBy notes who paused e, "" when it runs. Caller holds e.op, or is the
// only one that knows e.
func (e *entry) setPausedBy(who string) {
	e.pausedBy = who
	if !e.suspendedAt.IsZero() {
		who = proto.PausedBySuspension
	}
	e.shownPausedBy.Store(who)
}

// pauseReason is pausedBy for those who don't hold e.op.
func (e *entry) pauseReason() string {
	who, _ := e.shownPausedBy.Load().(string)
	return who
}

// pausedByUser makes the pause of e a client's, for the next process too. Caller
// holds e.op.
func (n *Node) pausedByUser(e *entry) error {
	switch e.state.get() {
	case proto.StatePaused, proto.StateHibernated:
	default:
		return nil
	}
	if e.pausedBy == proto.PausedByUser {
		return nil
	}
	before := e.pausedBy
	e.setPausedBy(proto.PausedByUser)
	if e.recorded {
		if err := n.record(e, e.policy, e.spec); err != nil {
			e.setPausedBy(before)
			return err
		}
	}
	if e.service != nil { // a pause that a restart of the machine undoes is none
		if err := n.saveService(e); err != nil {
			e.setPausedBy(before)
			return err
		}
	}
	n.keep(e)
	return nil
}

// pauseAgain puts back the pause of a client that a copy had to interrupt.
// If that fails, no call reaches the sandbox all the same and the reaper tries
// again. Caller holds e.op.
func (n *Node) pauseAgain(ctx context.Context, e *entry) {
	if err := n.pauseLocked(ctx, e); err != nil {
		e.setPausedBy(proto.PausedByUser)
		n.log.Error("a sandbox that a client had paused still runs after a fork of it", "sandbox", e.id, "err", err)
		return
	}
	if err := n.pausedByUser(e); err != nil {
		n.log.Error("the pause of a client is not on disk", "sandbox", e.id, "err", err)
	}
}

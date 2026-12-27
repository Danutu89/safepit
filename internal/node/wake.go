package node

import (
	"context"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// WakeAhead resumes a sandbox that is likely to be called soon, though nobody
// has called it yet. It takes only what costs little and what nobody asked for
// to be asleep: a sandbox that the reaper paused, not one that a client paused
// or that has to come back from disk. The others stay as they are.
//
// It is not a call. The sandbox pauses again after its usual time, its delete
// for being idle is not put off, and until a call comes it is not woken this
// way again: a client that opens a session every few minutes and does nothing
// must not keep it awake.
func (n *Node) WakeAhead(ctx context.Context, id string) (*proto.NodeSandbox, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if e.state.get() != proto.StatePaused || !e.dozing || e.aheadAt != 0 {
		return n.view(e), nil
	}
	// A request from before the pause that ends meanwhile is activity. It counts
	// as open until it has said so.
	open, last := e.open.Load(), e.lastActive.Load()
	if err := n.ensureRunning(ctx, e); err != nil {
		return nil, err
	}
	if open == 0 {
		e.lastActive.Store(last)
	}
	e.aheadAt = time.Now().UnixNano()
	return n.view(e), nil
}

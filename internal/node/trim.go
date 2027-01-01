package node

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// The disk of a microVM is a sparse file. It grows as the guest writes, and
// what the guest deletes stays in it until the guest says which blocks are free
// (runtime.Trimmer). The node asks for that every trimEvery while a sandbox
// runs, and before it pauses one that it will hibernate.
//
// It is housekeeping: it is not a call, it wakes nothing, nobody waits for it
// longer than the limits below, and when it fails only space is lost.
const (
	trimEvery = time.Hour
	// trimLimit is the time of one trim. The next one goes on where it stopped.
	trimLimit = 30 * time.Second
	// trimWait is how long the reaper puts off a pause, for a trim that runs or
	// for a place among the trimParallel ones on the node.
	trimWait     = time.Minute
	trimParallel = 2
	// A client waits for its pause, so that has less time for a trim, and none
	// for a sandbox whose disk had a trim, or was new, less than trimFresh ago.
	trimPauseLimit = 2 * time.Second
	trimFresh      = time.Minute
)

// trimState is what an entry knows about its trims.
type trimState struct {
	running atomic.Bool
	at      atomic.Int64 // Unix ns when the last one ended or, before it, the entry was made
	never   atomic.Value // string; the VM whose disk takes none
	waiting time.Time    // since when a pause waits; under entry.op
}

// trims says whether a trim of e may give something back.
func (n *Node) trims(e *entry) bool {
	t, ok := n.cfg.Runtime.(runtime.Trimmer)
	return ok && t.Trims() && e.trim.never.Load() != e.vm()
}

// trim asks the guest of a running sandbox for a trim, unless one runs already.
func (n *Node) trim(ctx context.Context, e *entry, limit time.Duration) {
	if !e.trim.running.CompareAndSwap(false, true) {
		return
	}
	defer e.trim.running.Store(false)
	vm, start := e.vm(), time.Now()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// Less for the guest: it says how far it got.
	res, err := e.guestCli.Trim(ctx, proto.TrimRequest{LimitMs: (limit * 3 / 4).Milliseconds()})
	// After a failure too: the next one is as far away as after a success.
	e.trim.at.Store(time.Now().UnixNano())
	took := time.Since(start).Round(time.Millisecond)
	var se *guest.StatusError
	switch {
	case errors.As(err, &se) && se.Code == http.StatusNotFound:
		// The agent of an older template.
		e.trim.never.Store(vm)
	case err != nil:
		n.log.WarnContext(ctx, "disk not trimmed", "sandbox", e.id, "took", took, "err", err)
	case !res.Supported:
		// Its VM, or the snapshot it came from, was made without discards.
		e.trim.never.Store(vm)
	default:
		n.log.DebugContext(ctx, "disk trimmed", "sandbox", e.id, "bytes", res.Bytes, "all", res.Done, "took", took)
	}
}

// startTrim starts a trim beside everything else that happens to e, if there is
// a place for it.
func (n *Node) startTrim(ctx context.Context, e *entry) {
	if e.trim.running.Load() {
		return
	}
	select {
	case n.trimming <- struct{}{}:
	default:
		return // a later tick tries again
	}
	go func() {
		defer func() { <-n.trimming }()
		n.trim(ctx, e, trimLimit)
	}()
}

// trimNowAndThen is the periodic trim of a running sandbox. Caller holds e.op.
func (n *Node) trimNowAndThen(ctx context.Context, e *entry) {
	if n.trims(e) && time.Since(time.Unix(0, e.trim.at.Load())) >= trimEvery {
		n.startTrim(ctx, e)
	}
}

// trimFirst says that the pause of an idle sandbox has to wait: its disk is
// trimmed before, so that its snapshot is small. e.op is not held meanwhile, so
// a call doesn't wait. Caller holds e.op.
func (n *Node) trimFirst(ctx context.Context, e *entry) (wait bool) {
	done := e.trim.at.Load() > e.idleSince().UnixNano() && !e.trim.running.Load()
	if done || !n.hibernates() || !n.trims(e) {
		e.trim.waiting = time.Time{}
		return false
	}
	if e.trim.waiting.Before(e.idleSince()) {
		e.trim.waiting = time.Now()
	}
	if time.Since(e.trim.waiting) >= trimWait {
		n.log.WarnContext(ctx, "paused before its disk was trimmed", "sandbox", e.id)
		e.trim.waiting = time.Time{}
		return false
	}
	n.startTrim(ctx, e)
	return true
}

// trimForPause trims the disk of a sandbox that a client pauses, when it may
// have something to give back. Caller holds e.op.
func (n *Node) trimForPause(ctx context.Context, e *entry) {
	if e.state.get() == proto.StateRunning && n.hibernates() && n.trims(e) &&
		time.Since(time.Unix(0, e.trim.at.Load())) >= trimFresh {
		n.trim(ctx, e, trimPauseLimit)
	}
}

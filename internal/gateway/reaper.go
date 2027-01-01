package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *Server) reapLoop() {
	interval := s.cfg.ReaperInterval
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	r := newReaping(func() bool { return true })
	for {
		select {
		case <-s.stop:
			return
		case <-s.loopCtx.Done():
			return
		case now := <-t.C:
			s.reapRound(r, now)
		}
	}
}

// reaperDestroyTimeout bounds one destroy of the reaper, so that one that hangs
// gives its place on the node to another.
const reaperDestroyTimeout = 30 * time.Second

// deleteTimeout bounds the destroy a client asked for. It goes on without the
// client: the node finishes what it began, so the record must follow. It is
// longer than the node's own limit for one operation.
const deleteTimeout = 90 * time.Second

// destroyMarkTTL is how long a destroy hides its sandbox from checkHeld. It
// has to outlast deleteTimeout and reaperDestroyTimeout, with room for the
// clocks of two replicas.
var destroyMarkTTL = 3 * time.Minute

// The two holders of destroyMark.
const (
	markDestroy = "destroy"
	markLost    = "lost"
)

// destroyMark names the lease that keeps a destroy and checkHeld apart, on any
// replica: between the node's part and the record's, a sandbox being deleted
// looks lost.
func destroyMark(id string) string { return "sandbox/" + id }

// createTimeout bounds a create or a fork on the gateway that runs it. It only
// has to be longer than the slowest honest one: a cross-node fork copies the
// memory and the disk through the snapshot store.
var createTimeout = 30 * time.Minute

// createGrace is what a create past createTimeout still gets to clean up after
// itself (discardTimeout), with room for the clocks of two replicas.
const createGrace = 5 * time.Minute

// abandoned reports whether sb is a create or fork nobody finishes any more:
// the gateway that ran it is gone. Every replica gives up after createTimeout,
// so none can still be at it.
func abandoned(sb store.Sandbox, now time.Time) bool {
	return sb.State == proto.StateCreating && now.Sub(sb.CreatedAt) > createTimeout+createGrace
}

// reapExpired is one round of the reaper from its beginning to its end.
func (s *Server) reapExpired(now time.Time) {
	r := newReaping(func() bool { return true })
	s.reapRound(r, now)
	r.wg.Wait()
}

// reapRound destroys abandoned creates, sandboxes past ExpiresAt and those
// lost more than lostRetention ago through the normal delete path (node destroy
// + store soft delete + usage events), and then those that were idle for too
// long: each node by itself, in the background. Each destroy has its own
// timeout; a disconnected node leaves the record untouched so the next tick
// retries (no orphaned VMs).
func (s *Server) reapRound(r *reaping, now time.Time) {
	ctx := s.baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	list, err := s.cfg.Store.ListSandboxes(ctx, "")
	if err != nil {
		s.log.WarnContext(ctx, "reaper: list sandboxes failed", "err", err)
		return
	}
	if s.loopCtx.Err() != nil {
		return // the server is stopping (Drain)
	}
	if now.Sub(s.authSavedAt) >= authSaveEvery {
		s.authSavedAt = now
		s.saveAuthsSoon(ctx, list)
	}
	s.pruneHistorySoon(ctx, now)
	s.pruneEventsSoon(ctx, now)
	s.pruneSent(ctx, now)
	s.pruneSnapshotKeys(ctx, now)
	over, idle := map[string][]store.Sandbox{}, map[string][]store.Sandbox{} // by node
	nodes := map[string]bool{}
	for _, sb := range list {
		if sb.IdleDeleteSec > 0 && sb.OwnerSuspendedAt == nil && sb.Suspended == "" && canBeIdle(sb) {
			idle[sb.NodeID] = append(idle[sb.NodeID], sb)
			nodes[sb.NodeID] = true
		}
		stuck := abandoned(sb, now)
		if sb.State == proto.StateLost {
			s.runLost(ctx, sb) // if who marked it so did not get to that
		}
		if sb.OwnerSuspendedAt != nil && !stuck && sb.State != proto.StateError {
			continue // its time stands still
		}
		if !stuck && !lostTooLong(sb, now) && (sb.ExpiresAt == nil || now.Before(*sb.ExpiresAt)) {
			continue
		}
		over[sb.NodeID] = append(over[sb.NodeID], sb)
		nodes[sb.NodeID] = true
	}
	for node := range nodes {
		r.start("node "+node, func() {
			r.each(ctx, over[node], func(sb store.Sandbox) { s.reapOver(ctx, sb, now) })
			s.reapIdle(ctx, r, node, idle[node], now)
		})
	}
	r.start("snapshots", func() { s.reapSnapshots(ctx, now) })
	s.clearLeftoversSoon(ctx, r, now)
}

// canBeIdle reports whether sb is in a state in which its node may find that
// nobody calls it. A state that isn't named here is left alone: it may be one of
// a newer gateway.
func canBeIdle(sb store.Sandbox) bool {
	switch sb.State {
	case proto.StateRunning, proto.StatePaused, proto.StateHibernated, proto.StateError:
		return true
	}
	return false
}

// reapOver destroys sb, whose time was over when the round began.
func (s *Server) reapOver(ctx context.Context, sb store.Sandbox, now time.Time) {
	stuck := abandoned(sb, now)
	if stuck {
		if _, err := s.cfg.Store.GetQueued(ctx, sb.ID); !errors.Is(err, store.ErrNotFound) {
			return // queueLoop puts it back
		}
	}
	dctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
	defer cancel()
	why := "timeout"
	switch {
	case stuck:
		why = "" // it never was a sandbox
	case sb.State == proto.StateError:
		why = "error"
	case sb.State == proto.StateLost:
		why = cmp.Or(sb.EndReason, "lost")
	default: // the list is from before the ones that this round has destroyed
		cur, err := s.cfg.Store.GetSandbox(dctx, sb.ID)
		if err != nil || cur.ExpiresAt == nil || now.Before(*cur.ExpiresAt) {
			return
		}
		why = cmp.Or(cur.EndReason, why)
	}
	if err := s.destroySandbox(dctx, sb, why); err != nil {
		s.log.WarnContext(ctx, "reaper: destroy expired sandbox failed, will retry", "sandbox", sb.ID, "err", err)
		return
	}
	if stuck && sb.ParentID != "" {
		// A cross-node fork may have left its copy in the shared store.
		if nc, err := s.resolveNode(ctx, sb.NodeID); err == nil {
			s.cleanupForkSnapshots(nc, "sandboxes/"+sb.ID+"/fork/")
		}
	}
	s.log.InfoContext(ctx, "reaper: destroyed sandbox", "sandbox", sb.ID, "abandoned_create", stuck)
}

// reapIdle deletes those of list, all on node, that nobody called for their
// IdleDeleteSec. The node knows when that was, and has the last word.
func (s *Server) reapIdle(ctx context.Context, r *reaping, node string, list []store.Sandbox, now time.Time) {
	if len(list) == 0 {
		return
	}
	nc, err := s.resolveNode(ctx, node)
	if err != nil {
		return // they wait until it is back
	}
	var held []proto.NodeSandbox
	lctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
	err = nc.do(lctx, http.MethodGet, "/internal/v1/sandboxes", nil, &held)
	cancel()
	if err != nil {
		s.log.WarnContext(ctx, "reaper: list the sandboxes of a node failed", "node", node, "err", err)
		return
	}
	seen := make(map[string]proto.NodeSandbox, len(held))
	for _, ns := range held {
		seen[ns.ID] = ns
	}
	list = slices.DeleteFunc(list, func(sb store.Sandbox) bool {
		ns := seen[sb.ID]
		return ns.State != proto.StatePaused && ns.State != proto.StateHibernated ||
			now.Sub(ns.LastActive) < time.Duration(sb.IdleDeleteSec)*time.Second
	})
	r.each(ctx, list, func(sb store.Sandbox) {
		dctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
		defer cancel()
		err := s.destroyWith(dctx, sb, "idle", func(nc *nodeConn) error {
			return nc.do(dctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/expire-idle", proto.NodeExpireIdleRequest{IdleSec: sb.IdleDeleteSec}, nil)
		})
		var ae *apiError
		switch {
		case err == nil:
			s.log.InfoContext(ctx, "reaper: deleted idle sandbox", "sandbox", sb.ID)
		case errors.As(err, &ae) && ae.code == http.StatusConflict: // called meanwhile
		default: // 404: the node is older than this gateway
			s.log.WarnContext(ctx, "reaper: delete idle sandbox failed, will retry", "sandbox", sb.ID, "node", node, "err", err)
		}
	})
}

// destroySandbox removes a sandbox's node resources and store record and
// records the destroy and egress_bytes usage events. If the sandbox's node
// is not connected it returns a 503 without touching the record (the node
// may still be running the VM); the reaper retries on a later tick. A lost
// sandbox has nothing on its node, so only its record goes. why is the reason
// its event has, "" for none.
func (s *Server) destroySandbox(ctx context.Context, sb store.Sandbox, why string) error {
	return s.destroyWith(ctx, sb, why, func(nc *nodeConn) error {
		err := nc.do(ctx, http.MethodDelete, "/internal/v1/sandboxes/"+sb.ID, nil, nil)
		var ae *apiError
		if errors.As(err, &ae) && ae.code == http.StatusNotFound {
			// The node doesn't have it, or not any more: it may have moved since sb
			// was read.
			if cur, err := s.cfg.Store.GetSandbox(ctx, sb.ID); err == nil && cur.NodeID != sb.NodeID {
				return errMoving
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			return nil
		}
		return err
	})
}

// destroyWith is destroySandbox with the node's part given: the record goes
// once onNode says that the node no longer has the sandbox.
func (s *Server) destroyWith(ctx context.Context, sb store.Sandbox, why string, onNode func(*nodeConn) error) error {
	if sb.State == proto.StateLost {
		return s.dropSandbox(ctx, sb, why, 0)
	}
	nc, err := s.resolveNode(ctx, sb.NodeID)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			return err
		}
		return &apiError{code: http.StatusServiceUnavailable, msg: "node " + sb.NodeID + " is not connected"}
	}
	// A refusal means that it moves, or that checkHeld is marking it as lost: then
	// the node did not have it even before this destroy.
	leases, _ := s.cfg.Store.(store.LeaseStore)
	if leases != nil {
		got, err := leases.AcquireLease(ctx, destroyMark(sb.ID), markDestroy, destroyMarkTTL, time.Now())
		if err != nil {
			return err
		}
		if !got {
			if cur, err := s.cfg.Store.GetSandbox(ctx, sb.ID); err == nil && (cur.MoveID != "" || cur.NodeID != sb.NodeID) {
				return errMoving
			}
		}
	}
	var ns proto.NodeSandbox
	// Read the node's byte counters just before the sandbox goes away so
	// the destroy records its egress volume.
	_ = nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes/"+sb.ID, nil, &ns)
	s.saveAuth(ctx, nc, sb)
	if err := onNode(nc); err != nil {
		return err
	}
	if err := s.dropSandbox(ctx, sb, why, ns.EgressBytesIn+ns.EgressBytesOut); err != nil {
		return err
	}
	// After a failure the mark stays until it expires: the node may still be
	// at it.
	if leases != nil {
		if err := leases.ReleaseLease(ctx, destroyMark(sb.ID), markDestroy); err != nil {
			s.log.WarnContext(ctx, "the mark of a destroyed sandbox is still in the store", "sandbox", sb.ID, "err", err)
		}
	}
	return nil
}

// dropSandbox removes the record of a sandbox its node no longer has.
func (s *Server) dropSandbox(ctx context.Context, sb store.Sandbox, why string, egress int64) error {
	ne := newEvent(ctx, proto.EventSandboxDeleted, why)
	var evs []store.Event
	var left *proto.NodeEvent
	if why != "" {
		if yes, _ := s.starting(ctx, sb); yes { // it had just got its place
			how := queueError
			if why == "user" {
				how = queueUser
			}
			e := newEvent(ctx, proto.EventSandboxQueueEnded, how)
			left, evs = &e, append(evs, aboutSandbox(sb, e))
		}
	}
	if why != "" {
		evs = append(evs, aboutSandbox(sb, ne))
	}
	failed := false
	err := s.recorded(func() error {
		err := s.cfg.Store.DeleteSandbox(ctx, sb.ID, evs...)
		if failed && errors.Is(err, store.ErrNotFound) {
			return nil // the first time did it, and only its answer got lost
		}
		failed = err != nil
		return err
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	s.viewers.close(sb.ID) // on another replica they end with the node's side
	s.usage(ctx, sb, "destroy")
	if egress > 0 {
		s.usageOf(ctx, sb, "egress_bytes", egress)
	}
	if left != nil {
		s.ended(ctx, sb, *left)
	}
	if why != "" {
		s.ended(ctx, sb, ne)
	}
	s.kickQueue()
	return nil
}

// checkQuota answers 429 when the owner or the key of sb, one of n sandboxes
// about to be made, would have more live sandboxes with them than q allows.
func (s *Server) checkQuota(ctx context.Context, sb store.Sandbox, n int, q store.Quota) error {
	if q.Owner <= 0 && q.Key <= 0 {
		return nil
	}
	list, err := s.cfg.Store.ListSandboxes(ctx, sb.OwnerID)
	if err != nil {
		return err
	}
	owned, keyed := 0, 0
	for _, old := range list {
		if old.State == proto.StateLost {
			continue
		}
		owned++
		if old.APIKeyID == sb.APIKeyID {
			keyed++
		}
	}
	if err := q.CheckN(owned, keyed, n); err != nil {
		return ownerErr(err)
	}
	return nil
}

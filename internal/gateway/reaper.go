package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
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
	for {
		select {
		case <-s.stop:
			return
		case now := <-t.C:
			s.reapExpired(now)
		}
	}
}

// reaperDestroyTimeout bounds one expired-sandbox destroy so a hung node
// cannot block the reaper loop.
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

// reapExpired destroys abandoned creates, sandboxes past ExpiresAt and those
// lost more than lostRetention ago through the normal delete path (node destroy
// + store soft delete + usage events). Each destroy has its own timeout; a
// disconnected node leaves the record untouched so the next tick retries (no
// orphaned VMs).
func (s *Server) reapExpired(now time.Time) {
	ctx := s.baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	list, err := s.cfg.Store.ListSandboxes(ctx, "")
	if err != nil {
		s.log.Warn("reaper: list sandboxes failed", "err", err)
		return
	}
	if now.Sub(s.authSavedAt) >= authSaveEvery {
		s.authSavedAt = now
		s.saveAuthsSoon(ctx, list)
	}
	s.pruneHistorySoon(ctx, now)
	s.pruneEventsSoon(ctx, now)
	s.pruneSent(ctx, now)
	for _, sb := range list {
		stuck := abandoned(sb, now)
		if stuck {
			if _, err := s.cfg.Store.GetQueued(ctx, sb.ID); !errors.Is(err, store.ErrNotFound) {
				continue // queueLoop puts it back
			}
		}
		if sb.State == proto.StateLost {
			s.runLost(ctx, sb) // if who marked it so did not get to that
		}
		if sb.OwnerSuspendedAt != nil && !stuck && sb.State != proto.StateError {
			continue // its time stands still
		}
		if !stuck && !lostTooLong(sb, now) && (sb.ExpiresAt == nil || now.Before(*sb.ExpiresAt)) {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
		why := "timeout"
		switch {
		case stuck:
			why = "" // it never was a sandbox
		case sb.State == proto.StateError:
			why = "error"
		case sb.State == proto.StateLost:
			why = cmp.Or(sb.EndReason, "lost")
		default: // the list is from before the ones that this loop has destroyed
			if cur, err := s.cfg.Store.GetSandbox(dctx, sb.ID); err != nil || cur.ExpiresAt == nil || now.Before(*cur.ExpiresAt) {
				cancel()
				continue
			} else {
				why = cmp.Or(cur.EndReason, why)
			}
		}
		err := s.destroySandbox(dctx, sb, why)
		cancel()
		if err != nil {
			s.log.Warn("reaper: destroy expired sandbox failed, will retry", "sandbox", sb.ID, "err", err)
			continue
		}
		if stuck && sb.ParentID != "" {
			// A cross-node fork may have left its copy in the shared store.
			if nc, err := s.resolveNode(ctx, sb.NodeID); err == nil {
				s.cleanupForkSnapshots(nc, "sandboxes/"+sb.ID+"/fork/")
			}
		}
		s.log.Info("reaper: destroyed sandbox", "sandbox", sb.ID, "abandoned_create", stuck)
	}
	s.reapSnapshots(ctx, now)
	s.reapIdle(ctx, list, now)
}

// reapIdle deletes the sandboxes that nobody called for their IdleDeleteSec.
// The nodes know when that was, and have the last word.
func (s *Server) reapIdle(ctx context.Context, list []store.Sandbox, now time.Time) {
	byNode := map[string][]store.Sandbox{}
	for _, sb := range list {
		if sb.IdleDeleteSec > 0 && sb.OwnerSuspendedAt == nil && sb.Suspended == "" && sb.State != proto.StateCreating && sb.State != proto.StateLost {
			byNode[sb.NodeID] = append(byNode[sb.NodeID], sb)
		}
	}
	for node, list := range byNode {
		nc, err := s.resolveNode(ctx, node)
		if err != nil {
			continue // the ones on it wait until it is back
		}
		var held []proto.NodeSandbox
		lctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
		err = nc.do(lctx, http.MethodGet, "/internal/v1/sandboxes", nil, &held)
		cancel()
		if err != nil {
			s.log.Warn("reaper: list the sandboxes of a node failed", "node", node, "err", err)
			continue
		}
		seen := make(map[string]proto.NodeSandbox, len(held))
		for _, ns := range held {
			seen[ns.ID] = ns
		}
		for _, sb := range list {
			ns := seen[sb.ID]
			if ns.State != proto.StatePaused && ns.State != proto.StateHibernated ||
				now.Sub(ns.LastActive) < time.Duration(sb.IdleDeleteSec)*time.Second {
				continue
			}
			dctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
			err := s.destroyWith(dctx, sb, "idle", func(nc *nodeConn) error {
				return nc.do(dctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/expire-idle", proto.NodeExpireIdleRequest{IdleSec: sb.IdleDeleteSec}, nil)
			})
			cancel()
			var ae *apiError
			switch {
			case err == nil:
				s.log.Info("reaper: deleted idle sandbox", "sandbox", sb.ID)
			case errors.As(err, &ae) && ae.code == http.StatusConflict: // called meanwhile
			default: // 404: the node is older than this gateway
				s.log.Warn("reaper: delete idle sandbox failed, will retry", "sandbox", sb.ID, "node", node, "err", err)
			}
		}
	}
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
			return nil
		}
		return err
	})
}

// destroyWith is destroySandbox with the node's part given: the record goes
// once onNode says that the node no longer has the sandbox.
func (s *Server) destroyWith(ctx context.Context, sb store.Sandbox, why string, onNode func(*nodeConn) error) error {
	if sb.State == proto.StateLost {
		return s.dropSandbox(ctx, sb, why, 0, false)
	}
	nc, err := s.resolveNode(ctx, sb.NodeID)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			return err
		}
		return &apiError{code: http.StatusServiceUnavailable, msg: "node " + sb.NodeID + " is not connected"}
	}
	// A refusal means that checkHeld is marking it as lost: the node did not
	// have it even before this destroy.
	leases, _ := s.cfg.Store.(store.LeaseStore)
	if leases != nil {
		if _, err := leases.AcquireLease(ctx, destroyMark(sb.ID), markDestroy, destroyMarkTTL, time.Now()); err != nil {
			return err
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
	// After a failure the mark stays until it expires: the node may still be
	// at it.
	return s.dropSandbox(ctx, sb, why, ns.EgressBytesIn+ns.EgressBytesOut, leases != nil)
}

// dropSandbox removes the record of a sandbox its node no longer has, and
// with it the mark of the destroy, if there is one.
func (s *Server) dropSandbox(ctx context.Context, sb store.Sandbox, why string, egress int64, marked bool) error {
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
	end := store.SandboxEnd{Usage: []store.UsageEvent{usageEvent(sb, "destroy", 0)}}
	if egress > 0 {
		end.Usage = append(end.Usage, usageEvent(sb, "egress_bytes", egress))
	}
	if marked {
		end.Lease, end.Holder = destroyMark(sb.ID), markDestroy
	}
	if err := s.cfg.Store.EndSandbox(ctx, sb.ID, end, evs...); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if marked { // somebody else removed the record
			if err := s.cfg.Store.(store.LeaseStore).ReleaseLease(ctx, end.Lease, end.Holder); err != nil {
				s.log.Warn("the mark of a destroyed sandbox is still in the store", "sandbox", sb.ID, "err", err)
			}
		}
		return nil
	}
	s.viewers.close(sb.ID) // on another replica they end with the node's side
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

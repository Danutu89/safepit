package gateway

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Owners who share the CPUs of their nodes (proto.CPUShared). A node finds out
// that a sandbox used all it had for too long, and tells it with an event
// (NodeEvent.ConstantUse), which it keeps until it is taken. From then on it is a
// matter of the owner: it is in the store, and the nodes of all its sandboxes
// hear of it as of any limit, see tellGuards.

// toldCPULimit is the limit that ev is about, as far as clients can be shown it.
func toldCPULimit(ev proto.NodeEvent) *proto.CPULimit {
	l := ev.CPULimit
	if ev.Type != proto.EventSandboxCPULimited && ev.Type != proto.EventSandboxCPURestored || l == nil {
		return nil
	}
	if l.Reason != proto.CPUBusyServer && l.Reason != proto.CPUConstantUse || !(l.VCPUs >= 0 && l.VCPUs < 1<<20) {
		return nil
	}
	return l
}

// usedConstantly limits the owners of the sandboxes that evs say it of. The same
// may come again.
func (s *Server) usedConstantly(ctx context.Context, nodeID string, evs []proto.NodeEvent) error {
	kick := false
	for _, told := range evs {
		l := toldCPULimit(told)
		if !told.ConstantUse || l == nil {
			continue
		}
		ev, ok := checked(told)
		if !ok {
			continue
		}
		sb, err := s.cfg.Store.GetSandbox(ctx, ev.SandboxID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if sb.NodeID != nodeID {
			continue
		}
		at, now := told.At, time.Now()
		if at.After(now) { // its clock is ahead
			at = now
		}
		if err := s.cfg.Store.LimitCPU(ctx, sb.OwnerID, at, at.Add(min(l.Until.Sub(told.At), proto.MaxCPULimited))); err != nil {
			return err
		}
		s.log.InfoContext(ctx, "a sandbox used all of its vCPUs for too long, so those of its owner have 1 each for a while", "owner", sb.OwnerID, "sandbox", sb.ID, "node", nodeID, "until", l.Until)
		kick = true
	}
	if kick {
		s.kickOwners()
	}
	return nil
}

func (s *Server) handleAdminLiftCPU(w http.ResponseWriter, r *http.Request, owner string) {
	o, err := s.cfg.Store.LiftCPU(r.Context(), owner, time.Now())
	if err != nil {
		s.writeErr(w, r, s.noOwner(err))
		return
	}
	s.kickOwners()
	s.answerOwner(w, r, o)
}

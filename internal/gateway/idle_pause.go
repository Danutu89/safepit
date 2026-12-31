package gateway

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// After how long an idle sandbox is paused (IdleLimits.IdlePauseSec): what its
// client asked for, within what its key and its owner allow.

// idleFor is what a sandbox with these limits has when c asks for sec, where 0
// is nothing in particular. A key has its own time then.
func (c caller) idleFor(has proto.IdleLimits, sec int) (proto.IdleLimits, error) {
	if sec < proto.NeverPause || sec > maxTimeoutSec {
		return has, badBody("idle_pause_sec must be from 1 to %d, 0 for the time of the server, or -1 for never", maxTimeoutSec)
	}
	most := 0
	if c.policy != nil {
		most = c.policy.IdlePauseSec
	}
	if most > 0 && (sec < 0 || sec > most) {
		return has, &apiError{code: http.StatusForbidden, msg: fmt.Sprintf("idle_pause_sec is over the %d seconds this API key allows", most)}
	}
	if del := has.IdleDeleteSec; del > 0 && (sec < 0 || sec > del) {
		return has, badBody("idle_pause_sec must be from 1 to %d, or 0: the sandbox is deleted after being idle for that long", del)
	}
	if err := ownerErr(c.limits().CheckIdlePause(sec)); err != nil {
		return has, err
	}
	if has.IdlePauseSec = sec; sec == 0 {
		has.IdlePauseSec = most
	}
	return has, nil
}

// idleNow is idleLimits as they hold for a sandbox of own. What only its node
// knows is left out.
func idleNow(l store.OwnerLimits, sb store.Sandbox) proto.IdleLimits {
	out, p := idleLimits(sb), l.IdlePause
	switch {
	case p == nil:
	case out.IdlePauseSec != 0:
		if out.IdlePauseSec = p.Hold(out.IdlePauseSec); out.IdlePauseSec == 0 {
			out.IdlePauseSec = proto.NeverPause
		}
	case p.MinSec == p.MaxSec && !p.CanDisable: // whatever the node does
		out.IdlePauseSec = p.MaxSec
	}
	return out
}

// newIdlePause returns what sb has when its client asks for sec, and its node.
func (s *Server) newIdlePause(ctx context.Context, c caller, sb store.Sandbox, sec int) (int, store.Node, error) {
	idle, err := c.idleFor(idleLimits(sb), sec)
	if err != nil {
		return 0, store.Node{}, err
	}
	n, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if err != nil {
		return 0, n, s.storeErr(err)
	}
	if !nodeCan(n, proto.NodeFeatureGuardTimes) {
		return 0, n, &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "node " + n.ID + " is older than this server and can't change idle_pause_sec: upgrade it"}
	}
	return idle.IdlePauseSec, n, nil
}

// ---- which nodes can ----

// guardNeeds are the features of a node on which all of g holds.
func guardNeeds(g proto.NodeGuard) []string {
	out := []string{proto.NodeFeatureGuard}
	if g.IdlePause != nil || g.MaxRun != nil || g.IdlePauseSec != nil && *g.IdlePauseSec < 0 {
		out = append(out, proto.NodeFeatureGuardTimes)
	}
	if g.CPU != nil {
		out = append(out, proto.NodeFeatureGuardCPU)
	}
	if g.Egress != nil {
		out = append(out, proto.NodeFeatureGuardEgress)
	}
	return out
}

// guardOn is g as it holds on the node n. What protects the machines of the
// server from a sandbox is not for those of its owner.
func guardOn(g proto.NodeGuard, n store.Node) proto.NodeGuard {
	if n.OwnerID != "" {
		g.CPU, g.Egress = nil, nil
	}
	return g
}

func knowsAll(n store.Node, needs []string) bool {
	return !slices.ContainsFunc(needs, func(f string) bool { return !nodeCan(n, f) })
}

// canGuard returns the nodes on which a new sandbox of own, with what it asks
// for, is held to what holds for it. Without anything that is all of them.
func canGuard(own *store.Owner, sb store.Sandbox, nodes []store.Node) ([]store.Node, error) {
	g := store.GuardOf(own, sb)
	g.NoStart = nil // the gateway sees to that
	if len(guardNeeds(g)) == 1 {
		return nodes, nil
	}
	able := slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool {
		needs := guardNeeds(guardOn(g, n))
		return len(needs) > 1 && !knowsAll(n, needs)
	})
	if len(able) == 0 && len(nodes) > 0 {
		return nil, errNoGuardNode
	}
	return able, nil
}

var errNoGuardNode = &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "no node is new enough for what holds for the sandboxes of this owner; update the nodes"}

package gateway

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A suspension holds from the moment it is in the store: authed, AdminHandler
// and every link look there. What follows makes the rest true, whoever wrote it
// (the admin API of any replica, or `sp owner suspend`): connections that were
// open are cut, and nodes are told of each sandbox, which then doesn't wake for
// a request that was already on its way.

const (
	ownerCheck = 2 * time.Second
	// settleParallel is how many sandboxes of one node are told at once: a
	// pause writes to its disk.
	settleParallel = 8
	settleTimeout  = 2 * time.Minute
)

func suspendedErr(sus *store.Suspension) error {
	return ownerErr(&store.SuspendedError{Reason: sus.Reason})
}

// ownerAsleep refuses a link to a sandbox whose owner is suspended. Whoever has
// a link need not be told why.
func ownerAsleep(sb store.Sandbox) error {
	if sb.OwnerSuspendedAt == nil {
		return nil
	}
	return &apiError{code: http.StatusForbidden, kind: proto.CodeOwnerSuspended, msg: "this sandbox is suspended"}
}

// asleepRoutes are what the admin token may still do for a suspended owner: read,
// and delete, what needs no running sandbox.
var asleepRoutes = map[string]bool{
	"GET /v1/me":                                   true,
	"GET /v1/templates":                            true,
	"GET /v1/sandboxes":                            true,
	"GET /v1/sandboxes/{id}":                       true,
	"DELETE /v1/sandboxes/{id}":                    true,
	"GET /v1/sandboxes/{id}/history":               true,
	"GET /v1/sandboxes/{id}/history/{exec}/output": true,
	"GET /v1/sandboxes/{id}/egress":                true,
	"GET /v1/sandboxes/{id}/egress/blocked":        true,
	"DELETE /v1/sandboxes/{id}/desktop/stream":     true,
	"GET /v1/access-requests":                      true,
	"GET /v1/snapshots":                            true,
	"GET /v1/snapshots/{id}":                       true,
	"DELETE /v1/snapshots/{id}":                    true,
	"GET /v1/snapshots/{id}/files":                 true,
	"GET /v1/secrets":                              true,
	"GET /v1/agent-accounts":                       true,
	"GET /v1/auth-profiles":                        true,
	"DELETE /v1/auth-profiles/{agent}":             true,
	"GET /v1/webhooks":                             true,
	"GET /v1/webhooks/{id}":                        true,
	"DELETE /v1/webhooks/{id}":                     true,
	"GET /v1/webhooks/{id}/deliveries":             true,
}

// ---- open connections ----

// openConns are the connections of this replica that outlive the check of their
// owner, by owner.
type openConns struct {
	mu   sync.Mutex
	cuts map[string]map[*func()]bool
}

// add has cut called when the owner is suspended, until done.
func (o *openConns) add(owner string, cut func()) (done func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cuts == nil {
		o.cuts = map[string]map[*func()]bool{}
	}
	if o.cuts[owner] == nil {
		o.cuts[owner] = map[*func()]bool{}
	}
	key := &cut
	o.cuts[owner][key] = true
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.cuts[owner], key)
		if len(o.cuts[owner]) == 0 {
			delete(o.cuts, owner)
		}
	}
}

func (o *openConns) any() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.cuts) > 0
}

func (o *openConns) cut(owner string) {
	o.mu.Lock()
	var all []func()
	for f := range o.cuts[owner] {
		all = append(all, *f)
	}
	o.mu.Unlock()
	for _, f := range all {
		go f() // closing may wait for the other side
	}
}

// cuttable is r whose context ends when the owner is suspended.
func (s *Server) cuttable(r *http.Request, owner string) (cut *http.Request, done func()) {
	ctx, cancel := context.WithCancel(r.Context())
	remove := s.conns.add(owner, cancel)
	return r.WithContext(ctx), func() { remove(); cancel() }
}

// ---- nodes ----

// kickOwners has the loop look now.
func (s *Server) kickOwners() {
	select {
	case s.ownerKick <- struct{}{}:
	default:
	}
}

// ownerLoop applies suspensions and their ends, and gives sandboxes the new
// values of secrets. A gateway that drains still cuts what is open on it.
func (s *Server) ownerLoop() {
	t := time.NewTicker(s.cfg.OwnerCheck)
	defer t.Stop()
	var matched time.Time
	for {
		kicked := false
		select {
		case <-s.baseCtx.Done():
			return
		case <-t.C:
		case <-s.ownerKick:
			kicked = true
		}
		if s.conns.any() {
			ctx, cancel := context.WithTimeout(s.baseCtx, s.cfg.OwnerCheck+5*time.Second)
			owners, err := s.cfg.Store.SuspendedOwners(ctx)
			cancel()
			if err != nil && s.baseCtx.Err() == nil {
				s.log.WarnContext(ctx, "suspended owners can't be listed", "err", err)
			}
			for _, o := range owners {
				s.conns.cut(o)
			}
		}
		if s.loopCtx.Err() != nil {
			continue // only the connections that are left are still this one's
		}
		if kicked || !s.ha || s.leader.Load() {
			s.settle(s.loopCtx)
			s.tellGuards(s.loopCtx)
			s.rollOut(s.loopCtx)
			if time.Since(matched) >= matchEvery {
				matched = time.Now()
				s.matchLoop(s.loopCtx)
			}
		}
	}
}

// settle tells the nodes of the sandboxes whose owner was suspended or came
// back. A node that is still at an earlier round is left to finish it.
func (s *Server) settle(ctx context.Context) {
	list, err := s.cfg.Store.ListUnsettled(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "sandboxes to suspend can't be listed", "err", err)
		}
		return
	}
	byNode := map[string][]store.Sandbox{}
	for _, sb := range list {
		byNode[sb.NodeID] = append(byNode[sb.NodeID], sb)
	}
	for id, list := range byNode {
		if _, busy := s.settling.LoadOrStore(id, true); busy {
			continue
		}
		go func() {
			defer s.settling.Delete(id)
			nc, err := s.resolveNode(ctx, id)
			if err != nil {
				return // when it is back
			}
			slots := make(chan struct{}, settleParallel)
			var wg sync.WaitGroup
			for _, sb := range list {
				slots <- struct{}{}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					if err := s.settleOne(ctx, nc, sb); err != nil && ctx.Err() == nil {
						s.log.WarnContext(ctx, "a node was not told of a suspension, will retry", "sandbox", sb.ID, "node", id, "suspended", sb.OwnerSuspendedAt != nil, "err", err)
					}
				}()
			}
			wg.Wait()
		}()
	}
}

// settleOne makes the node of sb do what its owner is.
func (s *Server) settleOne(ctx context.Context, nc *nodeConn, sb store.Sandbox) error {
	ctx, cancel := context.WithTimeout(ctx, settleTimeout)
	defer cancel()
	n, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if err != nil {
		return err
	}
	knows := nodeCan(n, proto.NodeFeatureSuspend)
	var ns proto.NodeSandbox
	call := func(method, what string) error {
		return nc.do(ctx, method, "/internal/v1/sandboxes/"+sb.ID+what, nil, &ns)
	}
	mark := ""
	switch suspended := sb.OwnerSuspendedAt != nil; {
	case suspended && knows:
		mark, err = store.SuspendedOnNode, call(http.MethodPut, "/suspension")
	case suspended:
		if err = call(http.MethodGet, ""); err != nil {
			break
		}
		if mark = store.SuspendedLeft; ns.State == proto.StateRunning || ns.PauseReason != proto.PausedByUser {
			mark, err = store.SuspendedPaused, call(http.MethodPost, "/pause")
		}
	case sb.Suspended == store.SuspendedOnNode && knows:
		err = call(http.MethodDelete, "/suspension")
	case sb.Suspended == store.SuspendedLeft:
	default:
		// Only this wakes what an older node paused for a client.
		err = call(http.MethodPost, "/resume")
	}
	var ae *apiError
	if errors.As(err, &ae) && (ae.code == http.StatusNotFound || ae.code == http.StatusGone) {
		return nil // not made yet, or the node lost it, which it tells by itself
	}
	if err != nil {
		return err
	}
	err = s.cfg.Store.MarkSuspended(ctx, sb.ID, sb.NodeID, sb.Suspended, mark)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
		return nil // deleted, or another replica was faster
	}
	if err == nil && ns.State != "" && ns.State != sb.State && sb.State != proto.StateCreating {
		sb.State = ns.State
		err = s.cfg.Store.UpdateSandbox(ctx, sb)
	}
	return err
}

// returned settles a sandbox whose owner came back, for a request that needs it
// now. The request goes on whatever comes of it, to the node's own answer.
func (s *Server) returned(ctx context.Context, nc *nodeConn, sb store.Sandbox) {
	if sb.Suspended == "" || sb.OwnerSuspendedAt != nil {
		return
	}
	if err := s.settleOne(ctx, nc, sb); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "a node was not told that a suspension is over", "sandbox", sb.ID, "err", err)
	}
}

func nodeCan(n store.Node, feature string) bool {
	return slices.Contains(nodeFeatures(n), feature)
}

func nodeFeatures(n store.Node) []string {
	if n.Features == "" {
		return []string{}
	}
	return strings.Split(n.Features, ",")
}

// storedFeatures is what a node says that it can do, as the store keeps it.
func storedFeatures(l []string) string {
	l = slices.DeleteFunc(slices.Clone(l), func(f string) bool {
		return f == "" || len(f) > 50 || strings.ContainsFunc(f, func(c rune) bool { return (c < 'a' || c > 'z') && c != '_' })
	})
	slices.Sort(l)
	return strings.Join(slices.Compact(l[:min(len(l), 50)]), ",")
}

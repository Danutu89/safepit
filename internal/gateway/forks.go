package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// newFork is the record of a copy of sb, not stored yet, and its egress policy;
// a nil one is that of the source, which only the node knows.
func (s *Server) newFork(ctx context.Context, c caller, sb store.Sandbox, req proto.ForkRequest) (store.Sandbox, *proto.EgressPolicy, error) {
	if err := checkMetadata(req.Metadata); err != nil {
		return store.Sandbox{}, nil, err
	}
	if sb.AgentAuth != "" {
		return store.Sandbox{}, nil, &apiError{code: http.StatusConflict, msg: "a sandbox with agent_auth can't be forked: two copies would share one session"}
	}
	if err := refuseWhileRun(sb); err != nil {
		return store.Sandbox{}, nil, err
	}
	egress, err := s.forkEgress(ctx, c, sb)
	if err != nil {
		return store.Sandbox{}, nil, err
	}
	idle := idleLimits(sb)
	if c.policy != nil {
		idle = c.idle()
	}
	child := store.Sandbox{
		ID:          newID("sb"),
		OwnerID:     sb.OwnerID,
		TemplateID:  sb.TemplateID,
		NodeID:      sb.NodeID,
		Runtime:     sb.Runtime,
		State:       proto.StateCreating,
		ParentID:    sb.ID,
		Metadata:    forkMetadata(sb, req.Metadata),
		ExpiresAt:   c.forkExpiry(sb, time.Now()), // the same moment, not a new period
		PreviewAuth: sb.PreviewAuth,
		VCPUs:       sb.VCPUs,
		MemoryMiB:   sb.MemoryMiB,
		DiskMiB:     sb.DiskMiB,

		APIKeyID:      c.keyID,
		IdlePauseSec:  idle.IdlePauseSec,
		IdleDeleteSec: idle.IdleDeleteSec,
	}
	if egress != nil {
		if child.EgressPolicy, err = s.sealPolicy(egress); err != nil {
			return store.Sandbox{}, nil, err
		}
		if child.Uses, err = s.usesOf(ctx, sb.OwnerID, egress); err != nil {
			return store.Sandbox{}, nil, err
		}
	}
	return child, egress, nil
}

// forkMetadata is what the request says, or what the source has, and always
// whose copy it is.
func forkMetadata(sb store.Sandbox, asked map[string]string) map[string]string {
	if asked == nil {
		asked = sb.Metadata
	}
	m := maps.Clone(asked)
	if m == nil {
		m = map[string]string{}
	}
	m[proto.ForkOf] = sb.ID
	return m
}

// forks makes req.Count copies of one moment of sb: all of them, or none. They
// are made on its node; with req.Elsewhere the ones that don't fit there go to
// others. The caller bounds ctx with createTimeout.
func (s *Server) forks(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, req proto.ForkRequest) ([]store.Sandbox, error) {
	if req.Count == 1 {
		child, err := s.fork(ctx, c, sb, nc, req)
		if err != nil {
			return nil, err
		}
		return []store.Sandbox{child}, nil
	}
	sb, err := s.fits(ctx, c, sb, nc, false)
	if err != nil {
		return nil, err
	}
	// A node that had no room after all is left out of the next try. All or none
	// are made, so that begins with new ones.
	full := map[string]bool{}
	for {
		out, refused, err := s.tryForks(ctx, c, sb, nc, req, full)
		if len(refused) == 0 || ctx.Err() != nil {
			return out, err
		}
		for _, id := range refused {
			full[id] = true
		}
	}
}

// tryForks is forks without the nodes in full. refused are those that had no room
// for theirs.
func (s *Server) tryForks(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, req proto.ForkRequest, full map[string]bool) (_ []store.Sandbox, refused []string, err error) {
	first, egress, err := s.newFork(ctx, c, sb, req)
	if err != nil {
		return nil, nil, err
	}
	children := make([]store.Sandbox, req.Count)
	for i := range children {
		children[i] = first
		children[i].Metadata = maps.Clone(first.Metadata)
		if i > 0 {
			children[i].ID = newID("sb")
		}
	}
	elsewhere, err := s.placeForks(ctx, c, sb, children, egress, req.Elsewhere == proto.ForkElsewhere, full)
	if err != nil {
		return nil, nil, err
	}
	conns := map[string]*nodeConn{sb.NodeID: nc}
	for _, child := range children {
		if conns[child.NodeID] == nil {
			if conns[child.NodeID], err = s.resolveNode(ctx, child.NodeID); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := s.createSandboxes(ctx, c, children); err != nil {
		return nil, nil, err
	}

	// errs is how each one went on its node: errNotAsked until it is asked.
	errs := slices.Repeat([]error{errNotAsked}, len(children))
	if elsewhere {
		err = s.forksThroughStore(ctx, sb, conns, children, egress, errs)
	} else {
		err = s.forksOnNode(ctx, sb, nc, children, egress, errs)
	}
	if err != nil {
		s.discardForks(ctx, children, errs)
		for i, e := range errs {
			if isNodeFull(e) && !slices.Contains(refused, children[i].NodeID) {
				refused = append(refused, children[i].NodeID)
			}
		}
		if slices.ContainsFunc(errs, func(e error) bool { return e != nil && !isNodeFull(e) && e != errNotAsked }) {
			refused = nil // something else is wrong as well
		}
		return nil, refused, err
	}
	out := make([]store.Sandbox, len(children))
	for i, child := range children {
		if out[i], err = s.recordCreated(ctx, child, sb, "fork"); err != nil {
			errs[i] = errNotAsked // it is gone
			s.discardForks(ctx, slices.Delete(slices.Clone(children), i, i+1), slices.Delete(slices.Clone(errs), i, i+1))
			return nil, nil, err
		}
	}
	return out, nil, nil
}

// errNotAsked is for a sandbox that no node was asked for, or that is gone: only
// its record is left. See nodeDidNothing.
var errNotAsked error = &apiError{code: http.StatusConflict, msg: "not started"}

// discardForks takes down the copies of a fork that failed. A nil in errs is one
// that runs.
func (s *Server) discardForks(ctx context.Context, children []store.Sandbox, errs []error) {
	var wg sync.WaitGroup
	for i, child := range children {
		cause := errs[i]
		if cause == nil {
			cause = errNotRecorded
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.discardSandbox(ctx, child, cause)
		}()
	}
	wg.Wait()
}

// placeForks sets the node of each of the children of sb: its own as far as
// there is room, and then what Pick chooses of the others that can run a copy.
// The nodes in full have none.
func (s *Server) placeForks(ctx context.Context, c caller, sb store.Sandbox, children []store.Sandbox, egress *proto.EgressPolicy, elsewhere bool, full map[string]bool) (some bool, err error) {
	src, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil // the node itself knows how much it takes
	}
	if err != nil {
		return false, s.storeErr(err)
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return false, s.storeErr(err)
	}
	load, err := s.loads(ctx, nodes)
	if err != nil {
		return false, err
	}
	w := wantFor(c, children[0], side(src.OwnerID))
	placed := func(id string) {
		l := load[id]
		l.Sandboxes++
		l.Taken, l.Egress = l.Taken.Plus(w.room), l.Egress+w.egress
		load[id] = l
	}
	room := 0
	if !full[src.ID] && !src.Cordoned && src.State != proto.NodeDraining && w.pools.Allows(src.Labels) {
		for room < len(children) {
			if yes, _ := roomOn(src, load[src.ID], w.room); !yes {
				break
			}
			room++
			placed(src.ID)
		}
	}
	if elsewhere && src.State != "ready" {
		room = 0 // it takes nothing new, and the client doesn't mind where
	}
	if room > 0 {
		if _, err := canGuard(c.own, children[0], []store.Node{src}); err != nil {
			return false, err
		}
	}
	if room == len(children) {
		return false, nil
	}
	refuse := func(why string) (bool, error) {
		if !w.pools.Allows(src.Labels) {
			return false, &apiError{code: http.StatusConflict, msg: fmt.Sprintf("the node %s takes no new sandboxes of this owner%s; none was made", src.ID, why)}
		}
		return false, &apiError{code: http.StatusConflict, msg: fmt.Sprintf("the node %s has room for %d of the %d forks%s; none was made", src.ID, room, len(children), why)}
	}
	if !elsewhere {
		return refuse(`; with "elsewhere": "allow" the others go to other nodes`)
	}
	if !sharesSnapshots(src) {
		return refuse(", and its snapshot store is not shared with other nodes")
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool { return !sharesSnapshots(n) })
	if nodes, err = canHoldAccounts(egress, nodes); err != nil {
		return false, err
	}
	if nodes, err = canGuard(c.own, children[0], nodes); err != nil {
		return false, err
	}
	w.copyOf, w.not = &src, maps.Clone(full)
	w.not[src.ID] = true // it has had its share
	for i := range children[room:] {
		dest, err := s.choose(ctx, func(connected func(string) bool) (store.Node, error) {
			return Pick(nodes, w, load, connected, time.Now())
		})
		if errors.Is(err, ErrNoCapacity) {
			return refuse(fmt.Sprintf(", and the other nodes%s that can run them for %d more", w.whose(), i))
		}
		if err != nil {
			return false, err
		}
		placed(dest.ID)
		children[room+i].NodeID, children[room+i].Runtime = dest.ID, dest.Runtime
	}
	return true, nil
}

// forksOnNode makes all the children on the node of sb with one call.
func (s *Server) forksOnNode(ctx context.Context, sb store.Sandbox, nc *nodeConn, children []store.Sandbox, egress *proto.EgressPolicy, errs []error) error {
	var req proto.NodeForksRequest
	for _, child := range children {
		req.Forks = append(req.Forks, proto.NodeForkRequest{NewID: child.ID, Egress: forNode(egress), IdleLimits: idleLimits(child)})
	}
	var got []proto.NodeSandbox
	err := nc.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/forks", req, &got)
	if err == nil && len(got) != len(children) {
		err = fmt.Errorf("node %s made %d forks and not %d", nc.id, len(got), len(children))
	}
	for i := range children {
		errs[i] = err
		if err == nil {
			children[i].State = got[i].State
		}
	}
	return tooOld(nc, err, "make several forks at once")
}

// forksThroughStore has sb saved to the store that the nodes share and starts
// every one of the children from there, those on its own node too: they are
// copies of the same moment.
func (s *Server) forksThroughStore(ctx context.Context, sb store.Sandbox, conns map[string]*nodeConn, children []store.Sandbox, egress *proto.EgressPolicy, errs []error) error {
	src := conns[sb.NodeID]
	prefix := "sandboxes/" + children[0].ID + "/fork/"
	defer s.cleanupForkSnapshots(src, prefix)
	key, err := s.transferKeyFor(ctx, conns)
	if err != nil {
		return err
	}
	var snap proto.NodeSnapshotResponse
	if err := src.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/snapshot", proto.NodeSnapshotRequest{NewID: children[0].ID, Key: key}, &snap); err != nil {
		return err
	}
	if egress == nil {
		egress = snap.Egress // the record doesn't know it, the node does
	}
	// A failure does not cancel the others: the deletion of a copy could get to its
	// node before the request to start it, and the copy would take a place after
	// the client was told that there is none.
	var wg sync.WaitGroup
	for i, child := range children {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ns proto.NodeSandbox
			errs[i] = conns[child.NodeID].do(ctx, http.MethodPost, "/internal/v1/sandboxes/restore", proto.NodeRestoreRequest{
				ID: child.ID, Template: child.TemplateID, Env: snap.Env, VCPUs: snap.VCPUs, MemoryMiB: snap.MemoryMiB, DiskMiB: snap.DiskMiB,
				Egress: forNode(egress), ManifestPrefix: snap.ManifestPrefix, KeepSnapshot: true, Key: key, IdleLimits: idleLimits(child),
			}, &ns)
			if errs[i] == nil {
				children[i].State = ns.State
			}
		}()
	}
	wg.Wait()
	return cmp.Or(errs...)
}

func (s *Server) handleForks(w http.ResponseWriter, r *http.Request, sb store.Sandbox, nc *nodeConn, req proto.ForkRequest) {
	list, err := s.forks(r.Context(), callerOf(r), sb, nc, req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := make([]proto.Sandbox, 0, len(list))
	for _, child := range list {
		out = append(out, callerOf(r).show(child))
	}
	writeJSON(w, http.StatusCreated, out)
}

// checkForks refuses what ForkRequest does not say.
func checkForks(req proto.ForkRequest) error {
	if req.Count < 0 || req.Count > proto.MaxForks {
		return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("count must be from 1 to %d", proto.MaxForks)}
	}
	if req.Elsewhere != "" && req.Elsewhere != proto.ForkElsewhere {
		return &apiError{code: http.StatusBadRequest, msg: `elsewhere must be "allow", or left out`}
	}
	return nil
}

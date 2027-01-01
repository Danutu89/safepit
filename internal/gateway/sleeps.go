package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The sleeping sandboxes of a node that is lost (docs/design/SEALED-SNAPSHOTS.md).
// Nodes say in the row which record in the bucket counts, and have it cleared before
// a guest runs again. Somebody says that a node is lost: from here a node that is
// gone and one that is cut off look the same. Then the gateway that leads has other
// nodes take what sleeps, and marks as lost what ran.

// handleSleeps is POST /internal/v1/nodes/{id}/sleeps.
func (s *Server) handleSleeps(w http.ResponseWriter, r *http.Request) {
	n, _, _, err := s.nodeAuth(r)
	if errors.Is(err, errNodeAuth) {
		err = &apiError{code: http.StatusNotFound, msg: "unknown node, register again"}
	}
	var req proto.SleepsRequest
	if err == nil {
		err = decodeLenient(r, &req)
	}
	if err == nil && len(req.Sandboxes) > proto.MaxSleeps {
		err = &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("at most %d sandboxes at once", proto.MaxSleeps)}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	var out proto.SleepsAnswer
	for _, id := range slices.Sorted(maps.Keys(req.Sandboxes)) {
		said := req.Sandboxes[id]
		if !storableText(id) || !storableText(said.Sleep) || len(said.Sleep) > 64 {
			s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "a report that makes no sense"})
			return
		}
		is, at, err := s.cfg.Store.SetSleep(r.Context(), n.ID, id, said.Sleep, said.N)
		if err != nil {
			s.writeErr(w, r, s.storeErr(err))
			return
		}
		switch is {
		case store.SleepBehind:
			if out.Behind == nil {
				out.Behind = map[string]int64{}
			}
			out.Behind[id] = at
		case store.SleepMoving:
			out.Moving = append(out.Moving, id)
		case store.SleepForeign:
			out.Foreign = append(out.Foreign, id)
		case store.SleepGone:
			out.Gone = append(out.Gone, id)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// nodeGivenUp is why a sandbox was lost that ran on a node which somebody gave up.
const nodeGivenUp = "its node was lost while it ran"

// lostWithNode is how a try of takeOver ends for a sandbox that is lost.
type lostWithNode struct{}

func (lostWithNode) Error() string { return nodeGivenUp }

const takeMissingTries = 3 // nodes that look for a record before there is none

// takeOver does r, about a sandbox of a node that is lost, and returns the node that
// has it now. It is move without the node that it leaves: what that has written into
// the bucket is all there is.
func (s *Server) takeOver(ctx context.Context, r store.MoveRequest) (to string, err error) {
	id := r.SandboxID
	ctx, release, err := s.holdSandbox(ctx, id, newID("take"))
	if err != nil {
		return "", err
	}
	defer release()
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", moveRefused{errors.New("the sandbox is gone")}
	case err != nil:
		return "", err
	case sb.NodeID != r.From:
		return sb.NodeID, nil // an earlier try did it, and could not say so
	case sb.MoveID != "":
		return "", errMoving // endDeadMoves gets to it
	case sb.State == proto.StateLost:
		return "", lostWithNode{}
	case !canBeLost(sb):
		return "", moveRefused{errors.New("the sandbox is in the state " + sb.State)}
	}
	from, err := s.cfg.Store.GetNode(ctx, r.From)
	if err != nil {
		return "", err
	}
	if from.OwnerID != "" {
		return "", moveRefused{errOwnNode}
	}
	if err := s.reallyLost(ctx, from, id); err != nil {
		return "", err
	}
	asleep := sb.Sleep != "" || sb.State == proto.StateHibernated && sb.SleepN == 0
	if !sharesSnapshots(from) || !nodeCan(from, proto.NodeFeatureSleeps) {
		if !asleep {
			return "", s.loseWithNode(ctx, sb)
		}
		if !sharesSnapshots(from) {
			return "", moveRefused{errors.New("it sleeps on the disk of its node: only that node can wake it")}
		}
		return "", moveRefused{errors.New("its node was last of a version that doesn't keep its record in the bucket: only that node can wake it")}
	}

	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return "", err
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool {
		return n.ID == from.ID || !sharesSnapshots(n) || !nodeCan(n, proto.NodeFeatureSleeps) || !nodeCan(n, proto.NodeFeatureMove)
	})
	// It stays asleep, so it needs no room yet. When it wakes, its node looks for that
	// as for any other (moves_wake.go).
	own, err := s.ownerOf(ctx, sb.OwnerID)
	if err != nil {
		return "", err
	}
	on := side(from.OwnerID)
	w := placing{on: on, runtime: from.Runtime, like: &from, pools: poolsOf(own, on), not: map[string]bool{}}
	var why []error
	for missing := 0; ; {
		n, _, err := s.pickNode(ctx, nodes, w)
		if n.ID == "" && !errors.Is(err, ErrNoCapacity) {
			return "", err
		}
		if n.ID == "" {
			why = append(why, errors.New("no other node with this snapshot store and the runtime "+from.Runtime+w.whose()+" is ready and has room"))
			return "", errors.Join(why...)
		}
		w.not[n.ID] = true
		err = s.takeOn(ctx, n.ID, sb, r.Unreported)
		switch code := moveCode(err); {
		case err == nil:
			return n.ID, nil
		case code == proto.CodeSleepUnreported:
			return "", moveRefused{errors.New("it fell asleep, or changed in its sleep, after the last that its node could report: --accept-unreported takes it as the bucket has it")}
		case code == proto.CodeSleepMissing && !asleep:
			return "", s.loseWithNode(ctx, sb)
		case code == proto.CodeSleepMissing:
			if missing++; missing < takeMissingTries && len(w.not) < len(nodes) {
				continue // the bucket of the others may be the right one
			}
			if sb.Sleep == "" {
				return "", moveRefused{errors.New("the bucket has no record of it: it fell asleep before its node kept one there, and only that node can wake it")}
			}
			return "", moveRefused{errors.New("the bucket no longer has the record that its node reported")}
		case ctx.Err() != nil:
			return "", err
		}
		why = append(why, fmt.Errorf("%s: %w", n.ID, err))
	}
}

// reallyLost refuses to take a sandbox from a node that is there and has it. One
// that came back without its data is as good as lost.
func (s *Server) reallyLost(ctx context.Context, from store.Node, id string) error {
	if from.State == "revoked" || time.Since(from.LastHeartbeat) > NodeTTL {
		return nil
	}
	nc, err := s.resolveNode(ctx, from.ID)
	var held proto.HeldSandboxes
	if err == nil {
		err = nc.do(ctx, http.MethodGet, "/internal/v1/held", nil, &held)
	}
	if err != nil || held.SandboxIDs == nil {
		return moveRefused{errors.New("the node " + from.ID + " still sends heartbeats: it is not lost")}
	}
	if slices.Contains(*held.SandboxIDs, id) {
		return moveRefused{errors.New("the node " + from.ID + " is there and has the sandbox: sp node drain moves it")}
	}
	return nil
}

// loseWithNode marks sb as lost. The caller holds it.
func (s *Server) loseWithNode(ctx context.Context, sb store.Sandbox) error {
	marked, err := s.markLostHeld(ctx, sb, nodeGivenUp)
	if err != nil {
		return err
	}
	if !marked {
		return errors.New("the sandbox changed meanwhile")
	}
	s.log.WarnContext(ctx, "sandbox lost with its node", "sandbox", sb.ID, "node", sb.NodeID, "state", sb.State)
	return lostWithNode{}
}

// takeOn has the node to take sb from the bucket. While the row has the mark, the
// node that is lost can't have its sleep cleared, so it can't wake it either.
func (s *Server) takeOn(ctx context.Context, to string, sb store.Sandbox, unreported bool) error {
	b, err := s.resolveNode(ctx, to)
	if err != nil {
		return err
	}
	m := newID("move")
	if err := s.cfg.Store.BeginTakeover(ctx, sb.ID, m, sb.NodeID, to, sb.Sleep, sb.SleepN); err != nil {
		return fmt.Errorf("the sandbox changed meanwhile: %w", err)
	}
	var taken proto.MoveTaken
	err = moveCall(ctx, b, moveCopyLimit, sb.ID, "take", proto.MoveTake{MoveID: m, Sleep: sb.Sleep, N: sb.SleepN, Unreported: unreported}, &taken)
	if err == nil {
		err = ctx.Err() // the lease may be somebody else's by now
	}
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveCancelLimit)
	defer cancel()
	if err != nil {
		if cerr := s.recorded(func() error { return s.cfg.Store.CancelMove(after, sb.ID, m) }); cerr != nil {
			s.log.WarnContext(ctx, "moves: a takeover that failed is not cancelled yet", "sandbox", sb.ID, "err", cerr)
			return err // endDeadMoves settles it
		}
		s.settleMove(ctx, b, sb.ID, m, false)
		return err
	}
	if err := s.cfg.Store.FinishMove(after, sb.ID, m); err != nil {
		var cur store.Sandbox // it may have happened all the same
		if rerr := s.recorded(func() (e error) { cur, e = s.cfg.Store.GetSandbox(after, sb.ID); return e }); rerr != nil {
			return errors.Join(err, rerr)
		}
		if cur.NodeID != to {
			_ = s.cfg.Store.CancelMove(after, sb.ID, m)
			s.settleMove(ctx, b, sb.ID, m, false)
			return err
		}
	}
	s.log.InfoContext(ctx, "took a sandbox over from a node that is lost", "sandbox", sb.ID, "from", sb.NodeID, "to", to, "slept", taken.SleptAt)
	s.settleMove(ctx, b, sb.ID, m, true)
	return nil
}

// forgetForeign tells a node which of the sandboxes that it has are not its own: it
// was given up, and came back. ids are those without a row that names the node, or
// that were lost with it.
func (s *Server) forgetForeign(ctx context.Context, nc *nodeConn, ids []string) (left []string) {
	n, err := s.cfg.Store.GetNode(ctx, nc.id)
	if err != nil || !nodeCan(n, proto.NodeFeatureSleeps) {
		return ids
	}
	for _, id := range ids {
		if err := s.forgetOne(ctx, nc, id); err != nil {
			left = append(left, id)
			if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
				s.log.WarnContext(ctx, "a node still has a sandbox that is not its own, will retry", "sandbox", id, "node", nc.id, "err", err)
			}
		}
	}
	return left
}

// forgetOne holds the sandbox while it looks, so that no move brings it back to the
// node in between. ErrNotFound: nobody knows whose it is.
func (s *Server) forgetOne(ctx context.Context, nc *nodeConn, id string) error {
	ctx, release, err := s.holdSandbox(ctx, id, newID("forget"))
	if errors.Is(err, errSandboxHeld) {
		return nil // the next heartbeat comes soon
	}
	if err != nil {
		return err
	}
	defer release()
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	to := sb.NodeID
	switch {
	case sb.MoveID != "" || sb.State == proto.StateCreating:
		return nil
	case sb.NodeID != nc.id:
	case sb.State == proto.StateLost && sb.StateReason == nodeGivenUp:
		to = ""
	default:
		return nil // it is there after all
	}
	if err := moveCall(ctx, nc, moveSettleLimit, id, "forget", proto.MoveForget{To: to}, nil); err != nil {
		return err
	}
	s.log.WarnContext(ctx, "a node came back with a sandbox that is not its own any more: it forgot it", "sandbox", id, "node", nc.id, "now_on", to)
	return nil
}

// ---- How it is asked for ----

// AskLost asks for the sandboxes of a node that is lost to be taken by others, or to
// be marked as lost where they ran.
func AskLost(ctx context.Context, st store.Store, node string, q proto.LoseNodeRequest) ([]store.MoveRequest, error) {
	if n, err := st.GetNode(ctx, node); err != nil {
		return nil, err
	} else if n.OwnerID != "" {
		return nil, errOwnNode
	}
	on, err := OnNode(ctx, st, node)
	if err != nil {
		return nil, err
	}
	now := storeNow()
	rs := make([]store.MoveRequest, 0, len(on))
	for _, sb := range on {
		r := newMove(sb, "", false, proto.DrainNodeRequest{TimeoutSec: q.TimeoutSec}, now)
		r.Lost, r.Unreported = true, q.AcceptUnreported
		rs = append(rs, r)
	}
	if len(rs) == 0 {
		return rs, nil
	}
	return rs, st.RequestMoves(ctx, rs)
}

// SleepsOf counts what a lost node would leave: what other nodes can take, what
// sleeps without a record that they know of, and what runs, by the rows.
func SleepsOf(on []store.Sandbox) (taken, stay, lost int) {
	for _, sb := range on {
		switch {
		case sb.Sleep != "":
			taken++
		case sb.State == proto.StateHibernated && sb.SleepN == 0:
			stay++
		default:
			lost++
		}
	}
	return
}

func (s *Server) handleAdminLoseNode(w http.ResponseWriter, r *http.Request) {
	var req proto.LoseNodeRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = checkMoveTimeout(req.TimeoutSec)
	}
	if err == nil && req.Confirm != r.PathValue("node") {
		err = badBody("confirm must be the id of the node: what runs on it is lost")
	}
	if err == nil {
		if _, err = s.nodeOf(r); err == nil {
			if _, err = AskLost(r.Context(), s.cfg.Store, r.PathValue("node"), req); err != nil {
				err = s.moveErr(err, "node")
			}
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.answerLost(w, r, http.StatusAccepted)
}

func (s *Server) handleAdminLostNode(w http.ResponseWriter, r *http.Request) {
	s.answerLost(w, r, http.StatusOK)
}

func (s *Server) answerLost(w http.ResponseWriter, r *http.Request, status int) {
	n, err := s.nodeOf(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	rs, err := s.cfg.Store.ListMoves(r.Context(), n.ID, "")
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	d := proto.LostNode{Node: n, Moves: []proto.SandboxMove{}}
	for _, m := range rs {
		if m.Lost {
			d.Moves = append(d.Moves, apiMove(m))
		}
	}
	writeJSON(w, status, d)
}

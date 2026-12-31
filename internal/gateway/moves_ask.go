package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// How moves are asked for: by the admin API, and by sp node drain and sp node
// move, which write to the store of a server that runs or not.

const (
	defaultMoveTimeout = 10 * time.Minute
	maxMoveTimeout     = 24 * time.Hour
)

// ErrMovesUnderWay is the answer to a check of what is being moved.
var ErrMovesUnderWay = errors.New("it is being moved right now, see how that goes first")

// errOwnNode: what the node of an owner says is not enough to move a sandbox by,
// and it shares no snapshot store with others.
var errOwnNode = errors.New("the node belongs to an owner: its sandboxes can't move to another one")

func newMove(sb store.Sandbox, to string, drain bool, q proto.DrainNodeRequest, now time.Time) store.MoveRequest {
	wait := defaultMoveTimeout
	if q.TimeoutSec > 0 {
		wait = time.Duration(q.TimeoutSec) * time.Second
	}
	if q.Check {
		wait = 0 // the first answer is the answer
	}
	return store.MoveRequest{SandboxID: sb.ID, From: sb.NodeID, To: to, Drain: drain, Force: q.Force, Check: q.Check,
		Until: now.Add(wait), State: store.MoveWaiting, CreatedAt: now, UpdatedAt: now}
}

func anyWaiting(rs []store.MoveRequest) bool {
	return slices.ContainsFunc(rs, func(r store.MoveRequest) bool { return r.State == store.MoveWaiting && !r.Check })
}

// AskMove asks for one sandbox to be moved, and returns what it wrote.
func AskMove(ctx context.Context, st store.Store, id string, q proto.MoveSandboxRequest) (store.MoveRequest, error) {
	sb, err := st.GetSandbox(ctx, id)
	if err != nil {
		return store.MoveRequest{}, err
	}
	if q.Check {
		if old, err := st.ListMoves(ctx, "", id); err != nil {
			return store.MoveRequest{}, err
		} else if anyWaiting(old) {
			return store.MoveRequest{}, ErrMovesUnderWay
		}
	}
	r := newMove(sb, q.To, false, q.DrainNodeRequest, storeNow())
	return r, st.RequestMoves(ctx, []store.MoveRequest{r})
}

// AskDrain cordons a node and asks for all that is on it to be moved. What a
// drain asked for before, and still waits, is asked for again, but not what is
// named.
func AskDrain(ctx context.Context, st store.Store, node string, q proto.DrainNodeRequest, but ...string) ([]store.MoveRequest, error) {
	return askDrain(ctx, st, node, nil, q, but)
}

// askDrain is AskDrain, with the labels of the nodes that nothing should go to.
func askDrain(ctx context.Context, st store.Store, node string, avoid proto.NodeLabels, q proto.DrainNodeRequest, but []string) ([]store.MoveRequest, error) {
	if n, err := st.GetNode(ctx, node); err != nil {
		return nil, err
	} else if n.OwnerID != "" {
		return nil, errOwnNode
	}
	if q.Check {
		if old, err := st.ListMoves(ctx, node, ""); err != nil {
			return nil, err
		} else if anyWaiting(old) {
			return nil, ErrMovesUnderWay
		}
	} else if err := st.SetNodeCordoned(ctx, node, true); err != nil {
		return nil, err
	}
	on, err := OnNode(ctx, st, node)
	if err != nil {
		return nil, err
	}
	now := storeNow()
	rs := make([]store.MoveRequest, 0, len(on))
	for _, sb := range on {
		if !slices.Contains(but, sb.ID) {
			r := newMove(sb, "", true, q, now)
			r.Avoid = avoid.String()
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		return rs, nil
	}
	return rs, st.RequestMoves(ctx, rs)
}

// OnNode returns the sandboxes that keep a node from being empty: those that
// are lost, or never came to be, have nothing on it.
func OnNode(ctx context.Context, st store.Store, node string) ([]store.Sandbox, error) {
	all, err := st.ListNodeSandboxes(ctx, node)
	return slices.DeleteFunc(all, func(sb store.Sandbox) bool {
		return sb.State == proto.StateLost || sb.State == proto.StateError
	}), err
}

// storeNow is a time that every store gives back as it was.
func storeNow() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func apiMove(r store.MoveRequest) proto.SandboxMove {
	return proto.SandboxMove{SandboxID: r.SandboxID, From: r.From, To: r.To, State: r.State, Note: r.Note, Force: r.Force, Check: r.Check, NodeLost: r.Lost,
		Until: r.Until.UTC(), CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC()}
}

func checkMoveTimeout(sec int) error {
	if sec < 0 || sec > int(maxMoveTimeout/time.Second) {
		return badBody("timeout_sec must be between 0 and %d", int(maxMoveTimeout/time.Second))
	}
	return nil
}

func (s *Server) moveErr(err error, what string) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &apiError{code: http.StatusNotFound, msg: "no such " + what}
	case errors.Is(err, ErrMovesUnderWay), errors.Is(err, errOwnNode):
		return &apiError{code: http.StatusConflict, msg: fmt.Sprintf("this %s: %v", what, err)}
	}
	return s.storeErr(err)
}

func (s *Server) handleAdminMoveSandbox(w http.ResponseWriter, r *http.Request) {
	var req proto.MoveSandboxRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = checkMoveTimeout(req.TimeoutSec)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	m, err := AskMove(r.Context(), s.cfg.Store, r.PathValue("id"), req)
	if err != nil {
		s.writeErr(w, r, s.moveErr(err, "sandbox"))
		return
	}
	writeJSON(w, http.StatusAccepted, apiMove(m))
}

func (s *Server) handleAdminSandboxMove(w http.ResponseWriter, r *http.Request) {
	rs, err := s.cfg.Store.ListMoves(r.Context(), "", r.PathValue("id"))
	if err == nil && len(rs) == 0 {
		err = &apiError{code: http.StatusNotFound, msg: "nobody asked for this sandbox to be moved in the last day"}
	}
	if err != nil {
		s.writeErr(w, r, s.ownErr(err))
		return
	}
	writeJSON(w, http.StatusOK, apiMove(rs[0]))
}

func (s *Server) handleAdminDrainNode(w http.ResponseWriter, r *http.Request) {
	var req proto.DrainNodeRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = checkMoveTimeout(req.TimeoutSec)
	}
	if err == nil {
		if _, err = s.nodeOf(r); err == nil {
			if _, err = AskDrain(r.Context(), s.cfg.Store, r.PathValue("node"), req); err != nil {
				err = s.moveErr(err, "node")
			}
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.answerDrain(w, r, http.StatusAccepted)
}

func (s *Server) handleAdminNodeDrain(w http.ResponseWriter, r *http.Request) {
	s.answerDrain(w, r, http.StatusOK)
}

func (s *Server) answerDrain(w http.ResponseWriter, r *http.Request, status int) {
	n, err := s.nodeOf(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	on, err := OnNode(r.Context(), s.cfg.Store, n.ID)
	var rs []store.MoveRequest
	if err == nil {
		rs, err = s.cfg.Store.ListMoves(r.Context(), n.ID, "")
	}
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	d := proto.NodeDrain{Node: n, Empty: len(on) == 0, Moves: []proto.SandboxMove{}}
	for _, m := range rs {
		if m.Drain {
			d.Moves = append(d.Moves, apiMove(m))
		}
	}
	writeJSON(w, status, d)
}

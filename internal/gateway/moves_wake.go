package gateway

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox that sleeps takes no room, so there may be none when somebody uses it
// again. If another node has some, and both have the same snapshot store, it
// moves there first and the request follows it. Otherwise the client gets the
// node's 503 with proto.CodeNodeFull, and may try again.

// wakeMoves are the moves of sandboxes that have no room to wake, by sandbox.
type wakeMoves struct {
	mu  sync.Mutex
	all map[string]*wakeMove
}

// wakeMove is one of them, for every request that needs it.
type wakeMove struct {
	done  chan struct{}
	moved bool      // once done
	again time.Time // when it is worth another try, once done
}

// noRoomToWake reports whether resp is a node's word that the sandbox of req
// sleeps there and has no room to wake.
func noRoomToWake(req *http.Request, resp *http.Response) bool {
	return resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(proto.HeaderNodeFull) != "" &&
		!strings.Contains(req.URL.Path, "/move/")
}

// wakeElsewhere is follow for a sandbox that has to move before it can wake. If
// it can't, the answer is resp.
func (s *Server) wakeElsewhere(req *http.Request, body *replayBody, resp *http.Response) (*http.Response, error) {
	resp.Header.Del(proto.HeaderNodeFull)
	id := sandboxOfPath(req.URL.Path)
	if id == "" || s.cfg.Store == nil || !s.moveToWake(req.Context(), id) {
		body.release()
		return resp, nil
	}
	return s.follow(req, body, resp)
}

// moveToWake gives the sandbox id to a node where it can wake, and reports
// whether it has one now. All who ask at the same time wait for one move, which
// goes on when they leave.
func (s *Server) moveToWake(ctx context.Context, id string) bool {
	m := &s.moves.wakes
	m.mu.Lock()
	w := m.all[id]
	if w == nil {
		w = &wakeMove{done: make(chan struct{})}
		if m.all == nil {
			m.all = map[string]*wakeMove{}
		}
		now := time.Now()
		maps.DeleteFunc(m.all, func(_ string, o *wakeMove) bool { return o.over() && now.After(o.again) })
		m.all[id] = w
		s.inBackground(func() {
			mctx, cancel := context.WithTimeout(s.baseCtx, moveWaitLimit)
			defer cancel()
			moved, err := s.moveForRoom(mctx, id)
			if err != nil {
				s.log.InfoContext(ctx, "a sandbox has no room to wake, and did not move", "sandbox", id, "err", err)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			w.moved = moved
			if moved {
				delete(m.all, id)
			} else {
				w.again = time.Now().Add(moveRetry) // each try asks several nodes
			}
			close(w.done)
		})
	} else if w.over() && time.Now().After(w.again) {
		delete(m.all, id)
		m.mu.Unlock()
		return s.moveToWake(ctx, id)
	}
	m.mu.Unlock()
	select {
	case <-w.done:
		return w.moved
	case <-ctx.Done():
		return false
	}
}

func (w *wakeMove) over() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// moveForRoom moves the sandbox id to a node that has room for it to run. false
// without an error: it can't be, and that is nothing to tell the operator.
func (s *Server) moveForRoom(ctx context.Context, id string) (bool, error) {
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if err != nil {
		return false, err
	}
	if sb.MoveID != "" {
		return true, nil // follow waits for that move
	}
	from, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if err != nil {
		return false, err
	}
	if from.OwnerID != "" || !nodeCan(from, proto.NodeFeatureMove) {
		return false, nil
	}
	// Before anybody is asked: most often all are full, or this is the only node.
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return false, err
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureMove) })
	own, err := s.ownerOf(ctx, sb.OwnerID)
	if err != nil {
		return false, err
	}
	w := placing{copyOf: &from, pools: poolsOf(own, ""), room: proto.RoomOf(sb.VCPUs, sb.MemoryMiB), not: map[string]bool{from.ID: true}}
	if _, _, err := s.pickNode(ctx, nodes, w); errors.Is(err, ErrNoCapacity) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if old, _, err := s.olderReplica(ctx); err != nil || old != "" {
		return false, err // see runMoves
	}
	for {
		to, err := s.move(ctx, store.MoveRequest{SandboxID: id, From: from.ID}, true)
		if err == nil {
			if to != from.ID {
				s.log.InfoContext(ctx, "moved a sandbox that had no room to wake", "sandbox", id, "from", from.ID, "to", to)
			}
			return true, nil
		}
		if !errors.Is(err, errSandboxHeld) {
			return false, err
		}
		// Another gateway is at it, or it is being deleted: the row tells.
		select {
		case <-time.After(movePoll):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

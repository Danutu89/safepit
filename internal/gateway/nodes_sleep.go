package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// All sandboxes of a node go to sleep before its machine reboots. The admin API
// or sp node sleep-all writes that in the row of the node, the node hears of it
// in the answer of its next heartbeat, whichever replica that is from, and says
// in those after it how far it is. It ends when the node has restarted, when
// somebody takes it back, or after SleepFor.

// SleepFor is when a node goes on that hasn't restarted.
const SleepFor = time.Hour

// nodeSleep is store.Node.Sleep.
type nodeSleep struct {
	ID      string    `json:"id"`
	AskedAt time.Time `json:"asked_at"`
	// Node is what it said last, nil when it hasn't heard yet.
	Node *proto.NodeSleepAll `json:"node,omitempty"`
}

func (z nodeSleep) String() string {
	b, _ := json.Marshal(z)
	return string(b)
}

func sleepIn(n store.Node) (z nodeSleep, ok bool) {
	return z, n.Sleep != "" && json.Unmarshal([]byte(n.Sleep), &z) == nil && time.Since(z.AskedAt) < SleepFor
}

// allSleep reports whether nothing may run on n.
func allSleep(n store.Node) bool {
	z, ok := sleepIn(n)
	return ok && (z.Node == nil || z.Node.Error == "")
}

// SleepOf is how far n is with it, nil when nobody asked.
func SleepOf(n store.Node) *proto.NodeSleep {
	z, ok := sleepIn(n)
	if !ok {
		return nil
	}
	out := &proto.NodeSleep{State: proto.NodeSleepAsked, AskedAt: z.AskedAt, Until: z.AskedAt.Add(SleepFor)}
	if z.Node != nil {
		out.State, out.Left, out.Waiting, out.Error = proto.NodeSleepGoing, z.Node.Left, z.Node.Waiting, z.Node.Error
		if out.Error != "" {
			out.State = proto.NodeSleepRefused
		} else if out.Left == 0 {
			out.State = proto.NodeSleepAsleep
		}
	}
	return out
}

var (
	errNodeNotThere = &apiError{code: http.StatusConflict, msg: "the node is not connected"}
	errNoSleepAll   = &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "the node can't put all of its sandboxes to sleep: upgrade it"}
	errSleepChanged = &apiError{code: http.StatusConflict, msg: "this changed at the same moment, try again"}
)

// SleepAll asks for all sandboxes of a node to sleep, or with wake for the end
// of that. To ask again changes nothing, but after a refusal.
func SleepAll(ctx context.Context, st store.Store, id string, wake bool) error {
	for range nodeWriteTries {
		n, err := st.GetNode(ctx, id)
		if err != nil {
			return err
		}
		next := ""
		if !wake {
			if allSleep(n) {
				return nil
			}
			if n.State == "revoked" || time.Since(n.LastHeartbeat) > NodeTTL {
				return errNodeNotThere
			}
			if !nodeCan(n, proto.NodeFeatureSleepAll) {
				return errNoSleepAll
			}
			next = nodeSleep{ID: randomToken("zz_"), AskedAt: storeNow()}.String()
		}
		if n.Sleep == next {
			return nil
		}
		if ok, err := st.SwapNodeSleep(ctx, id, n.Sleep, next); ok || err != nil {
			return err
		}
	}
	return errSleepChanged
}

// nodeSleeps notes what n, as it was read for its heartbeat hb, says of that,
// and returns what it is to do. The answer of an older gateway has nothing.
func (s *Server) nodeSleeps(ctx context.Context, n store.Node, hb proto.HeartbeatRequest) *string {
	if !slices.Contains(hb.Features, proto.NodeFeatureSleepAll) {
		return nil
	}
	none := ""
	z, ok := sleepIn(n)
	if !ok {
		s.swapSleep(ctx, n, none)
		return &none
	}
	switch r := hb.SleepAll; {
	case r != nil && r.ID == z.ID:
		z.Node = heldTo(*r)
		s.swapSleep(ctx, n, z.String())
	case r == nil && z.Node != nil: // it knew of it
		s.log.InfoContext(ctx, "the node has restarted, its sandboxes may wake", "node", n.ID)
		s.swapSleep(ctx, n, none)
		return &none
	}
	return &z.ID
}

// heldTo is r without what the machine of somebody else could fill the table
// with.
func heldTo(r proto.NodeSleepAll) *proto.NodeSleepAll {
	const waiting, text = 20, 200
	r.Left = max(r.Left, 0)
	r.Waiting = slices.Clone(r.Waiting[:min(len(r.Waiting), waiting)])
	r.Waiting = slices.DeleteFunc(r.Waiting, func(id string) bool { return len(id) > text })
	r.Error = clientText(r.Error)
	return &r
}

func (s *Server) swapSleep(ctx context.Context, n store.Node, next string) {
	if n.Sleep == next {
		return
	}
	// If it is another one by now, the next heartbeat has that.
	if _, err := s.cfg.Store.SwapNodeSleep(ctx, n.ID, n.Sleep, next); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "how far a node is with putting its sandboxes to sleep is not written down", "node", n.ID, "err", err)
	}
}

func (s *Server) handleAdminNodeSleep(w http.ResponseWriter, r *http.Request) {
	s.answerNode(w, r, http.StatusAccepted, func(n proto.AdminNode) error { return s.sleepAll(r.Context(), n.ID, false) })
}

func (s *Server) handleAdminNodeWake(w http.ResponseWriter, r *http.Request) {
	s.answerNode(w, r, http.StatusOK, func(n proto.AdminNode) error { return s.sleepAll(r.Context(), n.ID, true) })
}

func (s *Server) sleepAll(ctx context.Context, id string, wake bool) error {
	err := SleepAll(ctx, s.cfg.Store, id, wake)
	if errors.Is(err, store.ErrNotFound) {
		return &apiError{code: http.StatusNotFound, msg: "no such node"}
	}
	return err
}

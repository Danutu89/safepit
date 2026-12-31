package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// ErrNoCapacity is returned when no node can take a sandbox.
var ErrNoCapacity = errors.New("scheduler: no ready node with free capacity")

// NodeTTL: a node without a heartbeat for this long is not scheduled on.
const NodeTTL = 3 * heartbeatInterval

// A side is whose nodes something runs on: those of the owner with that id, or
// with "" those that are there for every owner. Nothing ever goes from one to
// the other.
type side string

func (d side) has(n store.Node) bool { return n.OwnerID == string(d) }

// placing is what something needs of its node.
type placing struct {
	on      side
	runtime string // "" = any
	// copyOf is the node of the sandbox that it is a copy of, if that has to do:
	// a snapshot only restores on a node with the same runtime and cpu_template.
	copyOf *store.Node
	room   proto.Room
	egress int64           // the bytes a second that its owner's sandboxes may send, 0 = no limit
	not    map[string]bool // nodes that refused it, or that can't have it
}

// wantFor is what sb needs, which acts for c.
func wantFor(c caller, sb store.Sandbox, on side) placing {
	w := placing{on: on, room: proto.RoomOf(sb.VCPUs, sb.MemoryMiB), not: map[string]bool{}}
	if r := c.limits().EgressRate; r != nil {
		w.egress = r.BytesPerSec
	}
	return w
}

// may reports whether n is one of those to choose from, full or not.
func (w placing) may(n store.Node, connected func(id string) bool, now time.Time) bool {
	return w.on.has(n) && !w.not[n.ID] && n.State == "ready" && takesNew(n) && now.Sub(n.LastHeartbeat) <= NodeTTL &&
		(connected == nil || connected(n.ID)) && (w.runtime == "" || n.Runtime == w.runtime) &&
		(w.copyOf == nil || n.Runtime == w.copyOf.Runtime && n.CPUTemplate == w.copyOf.CPUTemplate)
}

// roomOn reports whether another sandbox that takes room fits on n by the
// records. perhaps: it does without those that are only starting, which the node
// may refuse yet; so it is worth asking a node that answers at once.
func roomOn(n store.Node, l store.NodeLoad, room proto.Room) (yes, perhaps bool) {
	res, says := n.Has()
	if says && res.DiskFull() {
		return false, false
	}
	fits := func(sandboxes int, taken proto.Room) bool {
		return (n.Capacity <= 0 || sandboxes < n.Capacity) && (!says || res.Fits(taken, room))
	}
	if fits(l.Sandboxes, l.Taken) {
		return true, true
	}
	return false, nodeCan(n, proto.NodeFeatureResources) && fits(l.Sandboxes-l.Starting, settled(l))
}

// settled is what those on a node take that are past their start.
func settled(l store.NodeLoad) proto.Room {
	return proto.Room{MemoryMiB: l.Taken.MemoryMiB - l.StartingRoom.MemoryMiB, VCPUs: l.Taken.VCPUs - l.StartingRoom.VCPUs}
}

// Pick chooses the node for w: ready, not cordoned, heartbeat fresh, connected
// and with room, by what its sandboxes on record take. Of those it is the one
// that has the largest share left, with w on it, of what it has least of. If one
// of them doesn't say what it has, it is the one with the fewest sandboxes, as
// before nodes said so. Ties go to the fewest sandboxes, and then by id.
func Pick(nodes []store.Node, w placing, load map[string]store.NodeLoad, connected func(id string) bool, now time.Time) (store.Node, error) {
	type candidate struct {
		store.Node
		left      float64
		sandboxes int
	}
	var fit, perhaps []candidate
	allSay := true
	for _, n := range nodes {
		if !w.may(n, connected, now) {
			continue
		}
		l := load[n.ID]
		yes, maybe := roomOn(n, l, w.room)
		if !yes && !maybe {
			continue
		}
		c, taken := candidate{Node: n, sandboxes: l.Sandboxes}, l.Taken
		if !yes {
			taken = settled(l)
		}
		if res, says := n.Has(); says {
			c.left = res.Left(taken.Plus(w.room), l.Egress+w.egress)
		} else {
			allSay = false
		}
		if yes {
			fit = append(fit, c)
		} else {
			perhaps = append(perhaps, c)
		}
	}
	if len(fit) == 0 {
		fit = perhaps
	}
	if len(fit) == 0 {
		return store.Node{}, ErrNoCapacity
	}
	best := slices.MinFunc(fit, func(a, b candidate) int {
		more := 0
		if allSay {
			more = cmp.Compare(b.left, a.left)
		}
		return cmp.Or(more, cmp.Compare(a.sandboxes, b.sandboxes), cmp.Compare(a.ID, b.ID))
	})
	return best.Node, nil
}

// loads is what is on each node. Without it a full node would look empty, so
// nothing is placed when it can't be read.
func (s *Server) loads(ctx context.Context, nodes []store.Node) (map[string]store.NodeLoad, error) {
	load, err := s.cfg.Store.LoadByNode(ctx)
	if err != nil {
		return nil, s.storeErr(err)
	}
	if !slices.ContainsFunc(nodes, func(n store.Node) bool { res, says := n.Has(); return says && res.PortMbps > 0 }) {
		return load, nil // what they may send makes no difference
	}
	egress, err := s.cfg.Store.EgressByNode(ctx)
	if err != nil {
		return nil, s.storeErr(err)
	}
	for id, rate := range egress {
		l := load[id]
		l.Egress = rate
		load[id] = l
	}
	return load, nil
}

// pickNode chooses one of nodes for w, and returns the way to it.
func (s *Server) pickNode(ctx context.Context, nodes []store.Node, w placing) (store.Node, *nodeConn, error) {
	load, err := s.loads(ctx, nodes)
	if err != nil {
		return store.Node{}, nil, err
	}
	n, err := s.choose(ctx, func(connected func(string) bool) (store.Node, error) {
		return Pick(nodes, w, load, connected, time.Now())
	})
	if err != nil {
		return store.Node{}, nil, err
	}
	nc, err := s.resolveNode(ctx, n.ID)
	return n, nc, err
}

// isNodeFull reports whether err is a node's word that it has no room, and that
// it did nothing: another one may do.
func isNodeFull(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.kind == proto.CodeNodeFull
}

// nextNode puts sb, which its node had no room for, on another one of nodes, on
// record too. Two gateways may have chosen the same node at once, and only the
// node knows.
func (s *Server) nextNode(ctx context.Context, sb *store.Sandbox, nodes []store.Node, w placing) (*nodeConn, error) {
	w.not[sb.NodeID] = true
	n, nc, err := s.pickNode(ctx, nodes, w)
	if err != nil {
		return nil, err
	}
	return nc, s.putOn(ctx, sb, n)
}

// putOn records that sb, which no node has yet, is to start on n.
func (s *Server) putOn(ctx context.Context, sb *store.Sandbox, n store.Node) error {
	sb.NodeID, sb.Runtime = n.ID, n.Runtime
	err := s.cfg.Store.UpdateSandbox(ctx, *sb)
	if errors.Is(err, store.ErrNotFound) {
		return &apiError{code: http.StatusConflict, msg: "sandbox " + sb.ID + " was deleted while it was starting"}
	}
	if err != nil {
		return s.storeErr(err)
	}
	return nil
}

// storedResources is what a node says that it has, as the store keeps it.
func storedResources(r *proto.NodeResources) string {
	if r == nil || !r.Sane() {
		return ""
	}
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(b)
}

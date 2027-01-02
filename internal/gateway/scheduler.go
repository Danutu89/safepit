package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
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
	// like is the node that something with a memory leaves. Those with the same
	// processor come first: most often no other one can take it, but only the nodes
	// know what that memory was made on.
	like   *store.Node
	pools  *proto.OwnerPools // of its owner: which nodes it may go to, and which first
	avoid  proto.NodeLabels  // nodes with these are being emptied
	room   proto.Room
	egress int64           // the bytes a second that its owner's sandboxes may send, 0 = no limit
	not    map[string]bool // nodes that refused it, or that can't have it
}

// wantFor is what sb needs, which acts for c.
func wantFor(c caller, sb store.Sandbox, on side) placing {
	w := placing{on: on, pools: poolsOf(c.own, on), room: proto.RoomOf(sb.VCPUs, sb.MemoryMiB), not: map[string]bool{}}
	if r := c.limits().EgressRate; r != nil {
		w.egress = r.BytesPerSec
	}
	return w
}

// poolsOf is the rule for what own has on that side. Its own nodes are in no pool.
func poolsOf(own *store.Owner, on side) *proto.OwnerPools {
	if own == nil || on != "" {
		return nil
	}
	return own.Pools
}

// limited reports whether there may be nodes that others can use and w can't.
func (w placing) limited() bool { return w.pools != nil && len(w.pools.Allow) > 0 }

// whose is added to what says that there is no node, where a rule may be why.
func (w placing) whose() string {
	if w.limited() {
		return " that this owner may use"
	}
	return ""
}

// may reports whether n is one of those to choose from, full or not.
func (w placing) may(n store.Node, connected func(id string) bool, now time.Time) bool {
	return w.on.has(n) && !w.not[n.ID] && n.State == "ready" && takesNew(n) && now.Sub(n.LastHeartbeat) <= NodeTTL &&
		w.pools.Allows(n.Labels) && !n.Labels.Match(w.avoid) &&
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

// rank orders the nodes that may take w before what is free on them counts, the
// least first.
func (w placing) rank(n store.Node) (r [2]int) {
	if w.like != nil && n.CPUTemplate != w.like.CPUTemplate {
		r[0] = 1
	}
	r[1] = w.pools.Rank(n.Labels)
	return r
}

// Pick chooses the node for w: ready, not cordoned, heartbeat fresh, connected,
// in a pool that w may use, and with room, by what its sandboxes on record take.
// Of those only the ones count that w.rank puts first. It is the one of them that
// has the largest share left, with w on it, of what it has least of. If one
// of them doesn't say what it has, it is the one with the fewest sandboxes, as
// before nodes said so. Ties go to the fewest sandboxes, and then by id.
func Pick(nodes []store.Node, w placing, load map[string]store.NodeLoad, connected func(id string) bool, now time.Time) (store.Node, error) {
	type candidate struct {
		store.Node
		left      float64
		says      bool
		sandboxes int
	}
	var fit, perhaps []candidate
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
			c.left, c.says = res.Left(taken.Plus(w.room), l.Egress+w.egress), true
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
	first := w.rank(slices.MinFunc(fit, func(a, b candidate) int {
		ra, rb := w.rank(a.Node), w.rank(b.Node)
		return slices.Compare(ra[:], rb[:])
	}).Node)
	fit = slices.DeleteFunc(fit, func(c candidate) bool { return w.rank(c.Node) != first })
	allSay := !slices.ContainsFunc(fit, func(c candidate) bool { return !c.says })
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
func (s *Server) pickNode(ctx context.Context, nodes []store.Node, w placing) (_ store.Node, _ *nodeConn, err error) {
	ctx, span := telemetry.Start(ctx, "gateway.pick_node", telemetry.Int("safepit.nodes.candidates", len(nodes)),
		telemetry.Int("safepit.nodes.excluded", len(w.not)), telemetry.Bool("safepit.placement.pools", w.limited()))
	defer span.EndErr(&err)
	nodes = s.withBeats(nodes)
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
	span.Set(telemetry.String("safepit.node.id", n.ID), telemetry.String("safepit.runtime", n.Runtime))
	nc, err := s.resolveNode(ctx, n.ID)
	return n, nc, err
}

// withBeats is nodes with the heartbeats that arrived here and may not be on
// record yet. Its record is written when the database has it on the disk, which
// a busy disk can hold for longer than NodeTTL: the node lives all the same.
func (s *Server) withBeats(nodes []store.Node) []store.Node {
	out, cloned := nodes, false
	for i, n := range nodes {
		nc, ok := s.nodes.get(n.ID)
		if !ok {
			continue
		}
		if at := time.Unix(0, nc.beatAt.Load()); at.After(n.LastHeartbeat) {
			if !cloned {
				out, cloned = slices.Clone(nodes), true
			}
			out[i].LastHeartbeat = at
		}
	}
	return out
}

// notTaken reports whether err means that the node has nothing of what it was
// asked to take, and that another one may do: it has no room, or it can't be
// reached, as when all machines of a provider went away at once.
func notTaken(err error) bool {
	var op *net.OpError
	return isNodeFull(err) || errors.Is(err, errNoTunnel) || errors.As(err, &op) && op.Op == "dial"
}

// isNodeFull reports whether err is a node's word that it has no room, and that
// it did nothing: another one may do.
func isNodeFull(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.kind == proto.CodeNodeFull
}

// lacksTemplate reports whether err is a node's word that it has no files of the
// template. It made nothing, and another one may have them: node-install.sh
// installs only base. The text says so, for nodes of every version.
func lacksTemplate(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.code == http.StatusInternalServerError && noTemplateText.MatchString(ae.msg)
}

// noTemplateText is runtime.NoTemplateError, with the reference to the node's log.
var noTemplateText = regexp.MustCompile(`template "[^"]*" is not installed on the node( \(ref [0-9a-f]+\))?$`)

// nextNode puts sb, which its node did not take, on another one of nodes, on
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

// anyFull reports whether there is a node that w may go to and that was not
// asked, after Pick found none: it has no room.
func (s *Server) anyFull(nodes []store.Node, w placing) bool {
	now := time.Now()
	return slices.ContainsFunc(s.withBeats(nodes), func(n store.Node) bool { return w.may(n, nil, now) })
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

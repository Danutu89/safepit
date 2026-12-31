package node

import (
	"errors"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// What the node has for sandboxes, and whether another one fits. The gateway
// chooses a node by its records, which may be late, and two gateways may choose
// the same one at once: so the node counts for itself, and refuses with
// proto.CodeNodeFull. The rule is proto.NodeResources.Fits for both.
//
// A sandbox takes its memory and its vCPUs while it runs or is paused, from
// before it starts. One that hibernates takes nothing, and has to find room when
// it wakes.

// ResourceSettings is what the operator says about the node's resources.
type ResourceSettings struct {
	// What the node keeps for itself; 0 for memory and disk is a part of what
	// there is, see keepMemory and keepDisk.
	KeepMemoryMiB, KeepCPUs, KeepDiskMiB int
	// How many times it gives out the rest. 0: it doesn't count it.
	MemoryOvercommit, CPUOvercommit float64
	PortMbps                        int // 0: not known
}

// DefaultResources gives out all of the memory once, and the CPUs four times.
var DefaultResources = ResourceSettings{MemoryOvercommit: 1, CPUOvercommit: 4}

var (
	errFull = publicError("node is full")
	// errNoRoom is for one that is new, or gets bigger.
	errNoRoom = publicError("the server has no room for a sandbox of this size now: try again later")
	// errNoRoomToWake is for one that sleeps here: the gateway may move it.
	errNoRoomToWake = publicError("the server of this sandbox has no room to wake it now: try again later")
)

// nodeFull reports whether err is that this node has no room, and nothing else:
// another one may do.
func nodeFull(err error) bool {
	return errors.Is(err, errFull) || errors.Is(err, errNoRoom) || errors.Is(err, errNoRoomToWake)
}

// keepMemory is what a machine with that many MiB keeps for its system, the node
// and what a VM takes beside the memory of its guest.
func keepMemory(total int64) int64 { return min(max(total/16, 256), 4<<10) }

// keepDisk is the same for the disk: a sandbox that can't write breaks.
func keepDisk(total int64) int64 { return min(total/20, 20<<10) }

// Entry is what the entry test of the machine found (sp node check).
type Entry struct {
	Closed   bool // the node takes no new sandboxes; those it has go on, and wake
	PortMbps int  // measured; 0: not known
}

func (n *Node) entry() Entry {
	if n.cfg.Entry == nil {
		return Entry{}
	}
	return n.cfg.Entry(n.cpuTemplate())
}

// resources is what the node has now, nil when its runtime doesn't know.
func (n *Node) resources() *proto.NodeResources {
	rt, ok := n.cfg.Runtime.(runtime.Roomer)
	if !ok {
		return nil
	}
	room, err := rt.Room()
	if err != nil {
		n.log.Warn("the node can't look at what it has", "err", err)
		return n.lastResources.Load()
	}
	set := n.cfg.Resources
	res := &proto.NodeResources{
		MemoryMiB: room.TotalMemory >> 20, CPUs: int64(room.CPUs), DiskMiB: room.TotalDisk >> 20, DiskFreeMiB: max(room.DiskBytes, 0) >> 20,
		KeepMemoryMiB: int64(set.KeepMemoryMiB), KeepCPUs: int64(set.KeepCPUs), KeepDiskMiB: int64(set.KeepDiskMiB),
		MemoryOvercommit: set.MemoryOvercommit, CPUOvercommit: set.CPUOvercommit, PortMbps: int64(set.PortMbps),
	}
	if res.PortMbps == 0 {
		res.PortMbps = int64(n.entry().PortMbps)
	}
	if res.KeepMemoryMiB == 0 {
		res.KeepMemoryMiB = keepMemory(res.MemoryMiB)
	}
	if res.KeepDiskMiB == 0 {
		res.KeepDiskMiB = keepDisk(res.DiskMiB)
	}
	n.lastResources.Store(res)
	return res
}

// room is what e takes while it takes any.
func (e *entry) room() proto.Room {
	r := e.asked
	if s := e.sizes.Load(); s != nil {
		r = proto.RoomOf(s.now.VCPUs, s.now.MemoryMiB)
	}
	if g := e.growing.Load(); g != nil {
		r.MemoryMiB, r.VCPUs = max(r.MemoryMiB, g.MemoryMiB), max(r.VCPUs, g.VCPUs)
	}
	return r
}

// holds reports whether e keeps its room although it sleeps.
func (e *entry) holds() bool { return time.Now().UnixNano() < e.heldUntil.Load() }

// hold keeps the room of e for it while it moves, or until it wakes after that.
func (e *entry) hold() { e.heldUntil.Store(time.Now().Add(reserveFor).UnixNano()) }

// takesRoom reports whether e has its memory on the node, or is about to.
func (e *entry) takesRoom() bool {
	switch e.state.get() {
	case proto.StateDestroyed:
		return false
	case proto.StateHibernated:
		return e.waking.Load() || e.holds()
	}
	return true
}

// taken is what all but id take, with the places that are held for those that
// will come. Caller holds n.mu.
func (n *Node) taken(id string) proto.Room {
	var sum proto.Room
	for other, e := range n.sbx {
		if other != id && e.takesRoom() {
			sum = sum.Plus(e.room())
		}
	}
	return sum.Plus(n.moves.room(id))
}

// fits reports whether id may take need beside the others. Caller holds n.mu.
func (n *Node) fits(res *proto.NodeResources, id string, need proto.Room) bool {
	return res == nil || res.Fits(n.taken(id), need)
}

// roomToWake takes the room that e needs to run, for as long as it wakes: until
// done it counts, and then its state says whether it does. Caller holds e.op.
func (n *Node) roomToWake(e *entry) (done func(), err error) {
	res := n.resources()
	n.mu.Lock()
	defer n.mu.Unlock()
	// The disk is no reason: who can't wake a sandbox can't clean up in it.
	if !e.holds() && !n.fits(res, e.id, e.room()) {
		return nil, errNoRoomToWake
	}
	e.waking.Store(true)
	return func() {
		if e.state.get() != proto.StateHibernated {
			e.heldUntil.Store(0)
		}
		e.waking.Store(false)
	}, nil
}

// roomToGrow takes what e needs to have the size to, until done. What it has
// already it keeps in any case: only more than that has to fit. Caller holds
// e.op.
func (n *Node) roomToGrow(e *entry, to proto.Size) (done func(), err error) {
	now, need := e.room(), proto.RoomOf(to.VCPUs, to.MemoryMiB)
	res := n.resources()
	n.mu.Lock()
	defer n.mu.Unlock()
	if res != nil {
		taken := n.taken(e.id)
		more := need
		if need.MemoryMiB <= now.MemoryMiB {
			more.MemoryMiB = 0
		}
		if need.VCPUs <= now.VCPUs {
			more.VCPUs = 0
		}
		if !res.Fits(taken, more) {
			return nil, errNoRoom
		}
	}
	e.growing.Store(&need)
	return func() { e.growing.Store(nil) }, nil
}

// room is what is held for sandboxes that come from other nodes, but for id.
func (m *moves) room(id string) (sum proto.Room) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire()
	for other, r := range m.reserved {
		if other != id && r.Memory > 0 {
			sum = sum.Plus(proto.RoomOf(r.VCPUs, int(r.Memory>>20)))
		}
	}
	return sum
}

// awake reports whether the place that is held for id is one to run in.
func (m *moves) awake(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reserved[id].Memory > 0
}

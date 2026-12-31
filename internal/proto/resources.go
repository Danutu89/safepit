package proto

import "math"

// CodeNodeFull: the node has no room for the sandbox now. It did nothing, and
// says so with 503. The gateway tries another node.
const CodeNodeFull = "node_full"

// HeaderNodeFull is "1" on an answer with CodeNodeFull about a sandbox that
// sleeps on the node and has no room to wake there. As with HeaderMoving the
// gateway goes by the header, and a node takes it out of what a guest answers.
const HeaderNodeFull = "X-Safepit-Node-Full"

// NodeResources is what a node has for its sandboxes, by its own word. A total
// of 0 is one that it doesn't know, and nothing is counted against that.
type NodeResources struct {
	MemoryMiB   int64 `json:"memory_mib" doc:"In all; 0: not known"`
	CPUs        int64 `json:"cpus" doc:"In all; 0: not known"`
	DiskMiB     int64 `json:"disk_mib" doc:"In all, where the sandboxes are; 0: not known"`
	DiskFreeMiB int64 `json:"disk_free_mib" doc:"Free on it when the node last said so"`
	// What it keeps for itself.
	KeepMemoryMiB int64 `json:"keep_memory_mib" doc:"Memory that no sandbox gets"`
	KeepCPUs      int64 `json:"keep_cpus" doc:"CPUs that no sandbox gets"`
	KeepDiskMiB   int64 `json:"keep_disk_mib" doc:"With less free than this the node takes no new sandboxes"`
	// How many times it gives out the rest.
	MemoryOvercommit float64 `json:"memory_overcommit" doc:"How many times the node gives out its memory; 0: it doesn't count it"`
	CPUOvercommit    float64 `json:"cpu_overcommit" doc:"How many times the node gives out its CPUs; 0: it doesn't count them"`
	PortMbps         int64   `json:"port_mbps,omitempty" doc:"The speed of its network port in Mbit/s, if its operator said it"`
}

// Room is memory and vCPUs: what sandboxes take, or ask for.
type Room struct {
	MemoryMiB int64 `json:"memory_mib"`
	VCPUs     int64 `json:"vcpus"`
}

// RoomOf is what a sandbox of this size takes while it runs, or is paused with
// its memory on the node. A size that is not known counts as the default one.
func RoomOf(vcpus, memoryMiB int) Room {
	if vcpus <= 0 {
		vcpus = DefaultVCPUs
	}
	if memoryMiB <= 0 {
		memoryMiB = DefaultMemoryMiB
	}
	return Room{MemoryMiB: int64(memoryMiB), VCPUs: int64(vcpus)}
}

// Plus is r and o together.
func (r Room) Plus(o Room) Room {
	return Room{MemoryMiB: r.MemoryMiB + o.MemoryMiB, VCPUs: r.VCPUs + o.VCPUs}
}

// NotCounted is the memory or the vCPUs of a node that sets no limit to them.
const NotCounted = -1

// ForSandboxes is what the node gives out in all, NotCounted for what it
// doesn't count.
func (n NodeResources) ForSandboxes() Room {
	return Room{MemoryMiB: givenOut(n.MemoryMiB, n.KeepMemoryMiB, n.MemoryOvercommit), VCPUs: givenOut(n.CPUs, n.KeepCPUs, n.CPUOvercommit)}
}

func givenOut(total, keep int64, times float64) int64 {
	if total <= 0 || times <= 0 {
		return NotCounted
	}
	return int64(math.Floor(float64(max(total-keep, 0)) * times))
}

// Fits reports whether need more fits beside what is taken. It is the one rule
// for the gateway, which goes by its records, and the node, which goes by what
// it has.
func (n NodeResources) Fits(taken, need Room) bool {
	all := n.ForSandboxes()
	fits := func(all, taken, need int64) bool { return all == NotCounted || need <= 0 || taken+need <= all }
	return fits(all.MemoryMiB, taken.MemoryMiB, need.MemoryMiB) && fits(all.VCPUs, taken.VCPUs, need.VCPUs)
}

// DiskFull reports whether the node takes no new sandboxes because of its disk.
// What sandboxes may write is not counted: they get their disks without having
// them reserved.
func (n NodeResources) DiskFull() bool { return n.DiskMiB > 0 && n.DiskFreeMiB <= n.KeepDiskMiB }

// Left is the share, from 0 to 1, that is left of what the node has least of,
// with taken on it and egress bytes a second promised to those that run. A node
// that counts nothing has all of it left.
func (n NodeResources) Left(taken Room, egress int64) float64 {
	left := 1.0
	of := func(free, all float64) {
		if all <= 0 {
			free, all = 0, 1
		}
		left = min(left, max(free/all, 0))
	}
	all := n.ForSandboxes()
	if all.MemoryMiB != NotCounted {
		of(float64(all.MemoryMiB-taken.MemoryMiB), float64(all.MemoryMiB))
	}
	if all.VCPUs != NotCounted {
		of(float64(all.VCPUs-taken.VCPUs), float64(all.VCPUs))
	}
	if n.DiskMiB > 0 {
		of(float64(n.DiskFreeMiB-n.KeepDiskMiB), float64(n.DiskMiB-n.KeepDiskMiB))
	}
	if n.PortMbps > 0 {
		port := float64(n.PortMbps) * 1e6 / 8
		of(port-float64(egress), port)
	}
	return left
}

// The most that a node is believed to have: 1 PiB of memory, 32 PiB of disk.
// Sums of what is on it don't overflow.
const (
	maxNodeMiB       = 1 << 35
	maxNodeCPUs      = 1 << 20
	maxNodeOvercount = 1000
)

// Sane reports whether the numbers can be those of a machine. A node of an owner
// may say anything.
func (n NodeResources) Sane() bool {
	for _, v := range []int64{n.MemoryMiB, n.DiskMiB, n.DiskFreeMiB, n.KeepMemoryMiB, n.KeepDiskMiB, n.PortMbps} {
		if v < 0 || v > maxNodeMiB {
			return false
		}
	}
	for _, v := range []int64{n.CPUs, n.KeepCPUs} {
		if v < 0 || v > maxNodeCPUs {
			return false
		}
	}
	for _, v := range []float64{n.MemoryOvercommit, n.CPUOvercommit} {
		if !(v >= 0 && v <= maxNodeOvercount) {
			return false
		}
	}
	return true
}

package proto

import (
	"math"
	"testing"
)

func node16() NodeResources {
	return NodeResources{MemoryMiB: 16 << 10, CPUs: 8, DiskMiB: 100 << 10, DiskFreeMiB: 100 << 10, KeepMemoryMiB: 1 << 10, MemoryOvercommit: 1, CPUOvercommit: 4}
}

func TestNodeResourcesFits(t *testing.T) {
	for name, c := range map[string]struct {
		node  func(*NodeResources)
		taken Room
		need  Room
		want  bool
	}{
		"empty":                     {need: Room{512, 1}, want: true},
		"the last of the memory":    {taken: Room{14 << 10, 1}, need: Room{1 << 10, 1}, want: true},
		"one MiB more":              {taken: Room{14 << 10, 1}, need: Room{1<<10 + 1, 1}},
		"what the node keeps":       {need: Room{16 << 10, 1}},
		"the last of the CPUs":      {taken: Room{0, 31}, need: Room{1, 1}, want: true},
		"one vCPU more":             {taken: Room{0, 32}, need: Room{1, 1}},
		"CPUs that it keeps":        {node: func(n *NodeResources) { n.KeepCPUs = 1 }, taken: Room{0, 28}, need: Room{1, 1}},
		"memory given out twice":    {node: func(n *NodeResources) { n.MemoryOvercommit = 2 }, need: Room{30 << 10, 1}, want: true},
		"memory that isn't counted": {node: func(n *NodeResources) { n.MemoryOvercommit = 0 }, need: Room{1 << 30, 1}, want: true},
		"CPUs that aren't counted":  {node: func(n *NodeResources) { n.CPUOvercommit = 0 }, need: Room{1, 1000}, want: true},
		"memory that isn't known":   {node: func(n *NodeResources) { n.MemoryMiB = 0 }, need: Room{1 << 30, 1}, want: true},
		"it keeps all that it has":  {node: func(n *NodeResources) { n.KeepMemoryMiB = 17 << 10 }, need: Room{1, 1}},
		// More is out than there is, and what is asked for takes none of it.
		"no more memory where there is too much out": {taken: Room{20 << 10, 1}, need: Room{0, 1}, want: true},
	} {
		n := node16()
		if c.node != nil {
			c.node(&n)
		}
		if got := n.Fits(c.taken, c.need); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestNodeResourcesLeft(t *testing.T) {
	n := node16()
	near := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: %v is left, want %v", what, got, want)
		}
	}
	near("empty", n.Left(Room{}, 0), 1)
	near("a third of the memory", n.Left(Room{5 << 10, 1}, 0), 2.0/3)
	near("half of the vCPUs", n.Left(Room{5 << 10, 16}, 0), 0.5)
	near("too much out", n.Left(Room{50 << 10, 1}, 0), 0)
	n.DiskFreeMiB, n.KeepDiskMiB = 28<<10, 20<<10
	near("a tenth of the disk", n.Left(Room{}, 0), 0.1)
	near("a rate, and no word of the port", n.Left(Room{}, 1<<40), 0.1)
	n = node16()
	n.PortMbps = 1000
	near("a quarter of the port", n.Left(Room{}, 93_750_000), 0.25)
	near("nothing is counted", NodeResources{}.Left(Room{1 << 20, 500}, 1<<40), 1)
	if n.DiskFull() {
		t.Error("an empty disk is full")
	}
	n.DiskFreeMiB, n.KeepDiskMiB = 5<<10, 5<<10
	if !n.DiskFull() || (NodeResources{}).DiskFull() {
		t.Error("the disk is full when only what the node keeps is free, and never when it isn't known")
	}
}

func TestNodeResourcesSane(t *testing.T) {
	if !node16().Sane() || !(NodeResources{}).Sane() {
		t.Error("a machine is taken for none")
	}
	for name, change := range map[string]func(*NodeResources){
		"less than nothing": func(n *NodeResources) { n.MemoryMiB = -1 },
		"keeps a debt":      func(n *NodeResources) { n.KeepMemoryMiB = -1 << 40 },
		"too much":          func(n *NodeResources) { n.MemoryMiB = math.MaxInt64 },
		"too many CPUs":     func(n *NodeResources) { n.CPUs = math.MaxInt64 },
		"endless":           func(n *NodeResources) { n.MemoryOvercommit = math.Inf(1) },
		"no number":         func(n *NodeResources) { n.CPUOvercommit = math.NaN() },
		"negative":          func(n *NodeResources) { n.CPUOvercommit = -1 },
	} {
		n := node16()
		change(&n)
		if n.Sane() {
			t.Errorf("%s: believed", name)
		}
	}
}

func TestRoomOf(t *testing.T) {
	if r := RoomOf(2, 4096); r != (Room{4096, 2}) {
		t.Errorf("%+v", r)
	}
	if r := RoomOf(0, 0); r != (Room{DefaultMemoryMiB, DefaultVCPUs}) {
		t.Errorf("a size that isn't known: %+v", r)
	}
}

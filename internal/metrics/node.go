package metrics

import (
	"io"
	"time"
)

// Node is what a node counts. nil counts nothing.
type Node struct {
	took    *Histograms
	lost    *Counters
	traffic Traffic
	egress  map[bool]*Counter
	ready   *Counters

	Sandboxes, Capacity                                *Gauges
	MemoryReserved, CPUsReserved, DiskReserved         *Gauges
	MemoryReservable, CPUsReservable                   *Gauges
	ReadyVMs, ReadyVMsMax, ReadyVMsMemory, EgressConns *Gauges
}

// operations are what a node does with a sandbox.
var operations = []string{"create", "fork", "restore", "wake", "resume", "pause", "hibernate", "destroy"}

// NewNode adds what a node counts to r.
func NewNode(r *Registry) *Node {
	if r == nil {
		return nil
	}
	n := &Node{
		took: r.Histogram("safepit_node_operation_duration_seconds",
			"How long work on a sandbox took. wake: from its snapshot until it runs. hibernate: until its snapshot is saved.",
			workBounds, Label{"operation", operations}, Label{"result", []string{"ok", "error"}}),
		lost:   r.Counter("safepit_node_sandboxes_lost_total", "Sandboxes that ended by themselves or can't run again, by reason.", lostReasons),
		egress: map[bool]*Counter{},
		ready: r.Counter("safepit_node_ready_vm_creates_total", "Creates that got a ready VM, and those that found none.",
			Label{"result", []string{"served", "missed"}}),
		Sandboxes:      r.Gauge("safepit_node_sandboxes", "Sandboxes on this node by state.", states),
		Capacity:       r.Gauge("safepit_node_sandboxes_max", "How many sandboxes this node takes (--capacity); not there without a limit."),
		MemoryReserved: r.Gauge("safepit_node_memory_reserved_bytes", "Memory of the sizes of the sandboxes that run or are paused, and of those that are on their way here."),
		CPUsReserved:   r.Gauge("safepit_node_cpus_reserved", "vCPUs of the sizes of the same sandboxes."),
		DiskReserved:   r.Gauge("safepit_node_disk_reserved_bytes", "Disk of the sizes of the sandboxes that run or are paused, if each filled its own."),
		MemoryReservable: r.Gauge("safepit_node_memory_reservable_bytes",
			"Memory that this node gives to sandboxes in all: without what it keeps, times --memory-overcommit; not there when it doesn't count it."),
		CPUsReservable: r.Gauge("safepit_node_cpus_reservable",
			"vCPUs that this node gives to sandboxes in all: without the CPUs that it keeps, times --cpu-overcommit; not there when it doesn't count them."),
		ReadyVMs:       r.Gauge("safepit_node_ready_vms", "VMs that wait restored for the next creates."),
		ReadyVMsMax:    r.Gauge("safepit_node_ready_vms_max", "How many of them this node keeps (--ready-vms)."),
		ReadyVMsMemory: r.Gauge("safepit_node_ready_vms_memory_bytes", "Memory that they hold."),
		EgressConns:    r.Gauge("safepit_node_egress_connections", "Connections of sandboxes to their egress proxies."),
	}
	bytes := r.Counter("safepit_node_sandbox_bytes_total",
		"Traffic of the sandboxes, as their usage counts it. in: downloads. out: all that left them.", direction)
	n.traffic = Traffic{In: bytes.With("in"), Out: bytes.With("out")}
	egress := r.Counter("safepit_node_egress_requests_total", "Connections and requests that the egress proxies let out or refused.",
		Label{"result", []string{"allowed", "denied"}})
	n.egress[true], n.egress[false] = egress.With("allowed"), egress.With("denied")
	return n
}

// Time begins an operation, which the returned func ends.
func (n *Node) Time(operation string) (done func(err *error)) {
	if n == nil {
		return func(*error) {}
	}
	began := time.Now()
	return func(err *error) {
		result := "ok"
		if *err != nil {
			result = "error"
		}
		n.took.With(operation, result).Observe(time.Since(began))
	}
}

// Lost counts a sandbox that is gone, for the reason that its owner reads.
func (n *Node) Lost(reason string) {
	if n != nil {
		n.lost.With(LostReason(reason)).Inc()
	}
}

// Traffic counts bytes that sandboxes sent and got.
func (n *Node) Traffic(in, out int64) {
	if n != nil {
		n.traffic.In.Add(uint64(max(in, 0)))
		n.traffic.Out.Add(uint64(max(out, 0)))
	}
}

// Egress counts what egress proxies let out and refused.
func (n *Node) Egress(allowed, denied int64) {
	if n != nil {
		n.egress[true].Add(uint64(max(allowed, 0)))
		n.egress[false].Add(uint64(max(denied, 0)))
	}
}

// ReadyCreates has the creates with and without a ready VM be read.
func (n *Node) ReadyCreates(served, missed func() float64) {
	n.ready.Read(served, "served")
	n.ready.Read(missed, "missed")
}

// CountBody counts what is read from rc.
func CountBody(rc io.ReadCloser, n *Counter) io.ReadCloser { return &countedBody{rc, n} }

type countedBody struct {
	io.ReadCloser
	n *Counter
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(uint64(max(n, 0)))
	return n, err
}

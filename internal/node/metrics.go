package node

import (
	"context"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/proto"
)

// resume has the runtime go on with a paused sandbox.
func (n *Node) resume(ctx context.Context, e *entry) (err error) {
	ctx, end := n.op(ctx, "resume", sandboxAttr(e.id))
	defer end(&err)
	return n.cfg.Runtime.Resume(ctx, e.vm())
}

// ShowMetrics has r show what this node has when it is asked.
func (n *Node) ShowMetrics(r *metrics.Registry) {
	m := n.cfg.Metrics
	if m == nil {
		return
	}
	if _, ok := n.ReadyVMs(); ok {
		m.ReadyCreates(
			func() float64 { st, _ := n.ReadyVMs(); return float64(st.Served) },
			func() float64 { st, _ := n.ReadyVMs(); return float64(st.Missed) })
	}
	r.OnScrape(func(context.Context) {
		entries := n.entries()
		n.meter.upTo(entries...) // what they sent since the last heartbeat
		states := map[string]int{}
		for _, e := range entries {
			states[e.state.get()]++
		}
		m.Sandboxes.SetAll(states)
		if n.cfg.Capacity > 0 {
			m.Capacity.Set(float64(n.cfg.Capacity))
		}
		taken, disk := n.reserved()
		m.MemoryReserved.Set(float64(taken.MemoryMiB << 20))
		m.CPUsReserved.Set(float64(taken.VCPUs))
		m.DiskReserved.Set(float64(disk))
		m.MemoryReservable.Forget()
		m.CPUsReservable.Forget()
		if res := n.resources(); res != nil {
			all := res.ForSandboxes()
			if all.MemoryMiB != proto.NotCounted {
				m.MemoryReservable.Set(float64(all.MemoryMiB << 20))
			}
			if all.VCPUs != proto.NotCounted {
				m.CPUsReservable.Set(float64(all.VCPUs))
			}
		}
		m.EgressConns.Set(float64(n.OpenEgress()))
		if st, ok := n.ReadyVMs(); ok {
			m.ReadyVMs.Set(float64(st.VMs))
			m.ReadyVMsMax.Set(float64(st.Limit))
			m.ReadyVMsMemory.Set(float64(st.MemoryBytes))
		}
	})
}

// reserved is what the node counts as taken when it is asked for more, and the
// bytes that the sandboxes among that could fill.
func (n *Node) reserved() (taken proto.Room, disk int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, e := range n.sbx {
		if s := e.sizes.Load(); s != nil && e.takesRoom() {
			disk += int64(s.now.DiskMiB) << 20
		}
	}
	return n.taken(""), disk
}

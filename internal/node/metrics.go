package node

import (
	"context"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/proto"
)

// resume has the runtime go on with a paused sandbox.
func (n *Node) resume(ctx context.Context, e *entry) (err error) {
	defer n.cfg.Metrics.Time("resume")(&err)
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
		var memory, cpus, disk int64
		for _, e := range entries {
			state := e.state.get()
			states[state]++
			s := e.sizes.Load()
			if s == nil || !takesRoom(state) {
				continue
			}
			memory += int64(s.now.MemoryMiB) << 20
			cpus += int64(s.now.VCPUs)
			disk += int64(s.now.DiskMiB) << 20
		}
		m.Sandboxes.SetAll(states)
		if n.cfg.Capacity > 0 {
			m.Capacity.Set(float64(n.cfg.Capacity))
		}
		m.MemoryReserved.Set(float64(memory))
		m.CPUsReserved.Set(float64(cpus))
		m.DiskReserved.Set(float64(disk))
		m.EgressConns.Set(float64(n.OpenEgress()))
		if st, ok := n.ReadyVMs(); ok {
			m.ReadyVMs.Set(float64(st.VMs))
			m.ReadyVMsMax.Set(float64(st.Limit))
			m.ReadyVMsMemory.Set(float64(st.MemoryBytes))
		}
	})
}

// takesRoom reports whether a sandbox in this state has memory on the node: one
// that sleeps doesn't.
func takesRoom(state string) bool {
	return state != proto.StateHibernated && state != proto.StateDestroyed
}

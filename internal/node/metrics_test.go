package node

import (
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/metrics"
)

// The metrics have the numbers by which the node takes a sandbox or refuses it.
func TestMetricsOfRoom(t *testing.T) {
	r := metrics.New()
	n, _ := newRoomNode(t, Config{Metrics: metrics.NewNode(r)})
	n.ShowMetrics(r)
	shows := func(what string, want ...string) {
		t.Helper()
		got := string(r.Text(t.Context()))
		for _, l := range want {
			name, _, ok := strings.Cut(l, " ")
			if has := strings.Contains(got, "\n"+l+"\n"); ok && !has || !ok && strings.Contains(got, "\n"+name+" ") {
				t.Errorf("%s: want %q in\n%s", what, l, got)
			}
		}
	}
	mustSized(t, n, "sb1", 2<<10, 3)
	mustSized(t, n, "sb2", 512, 1)
	shows("two that run", "safepit_node_memory_reserved_bytes 2684354560", "safepit_node_cpus_reserved 4",
		"safepit_node_memory_reservable_bytes 3221225472", "safepit_node_cpus_reservable 8")
	hibernate(t, n, "sb1")
	shows("one sleeps", "safepit_node_memory_reserved_bytes 536870912", "safepit_node_cpus_reserved 1")
	n.sbx["sb1"].hold()
	shows("and has a place to wake in", "safepit_node_memory_reserved_bytes 2684354560", "safepit_node_cpus_reserved 4")
	n.cfg.Resources = ResourceSettings{MemoryOvercommit: 2, KeepMemoryMiB: 1 << 10}
	shows("other settings", "safepit_node_memory_reservable_bytes 6442450944", "safepit_node_cpus_reservable")
}

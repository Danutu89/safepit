package gateway

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// A node whose parked tunnel count does not change must keep a fresh route:
// other replicas ignore routes older than routeTTL.
func TestNodeRoutesStayFreshWhenUnchanged(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.routeStore, s.replicaStore, s.replicaID = st, st, "r1"
	t0 := time.Now().UTC()
	if err := st.RegisterReplica(ctx, store.Replica{ID: "r1", InternalAddr: "/x", StartedAt: t0, HeartbeatAt: t0}, t0.Add(-replicaTTL)); err != nil {
		t.Fatal(err)
	}
	nc := newNodeConn("n1", "tok", "")
	c1, c2 := net.Pipe()
	defer c2.Close()
	nc.pool <- c1
	s.nodes.put(nc)

	// The replica heartbeats every 2 s and syncs its routes each time.
	for el := time.Duration(0); el <= 3*routeTTL; el += replicaHeartbeatInterval {
		now := t0.Add(el)
		if err := st.HeartbeatReplica(ctx, "r1", now); err != nil {
			t.Fatal(err)
		}
		s.syncRoutes(ctx, now)
		got, err := st.ListNodeRoutes(ctx, "n1", "r2", now.Add(-replicaTTL), now.Add(-routeTTL))
		if err != nil || len(got) != 1 {
			t.Fatalf("after %v: route to n1 not visible to other replicas: %v %v", el, got, err)
		}
	}

	// A row dropped by another replica's cleanup comes back with the
	// registration, even though the local routes did not change.
	if err := st.DeleteNodeRoutes(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	s.registerReplica(ctx)
	now := time.Now().UTC()
	if got, err := st.ListNodeRoutes(ctx, "n1", "r2", now.Add(-replicaTTL), now.Add(-routeTTL)); err != nil || len(got) != 1 {
		t.Fatalf("route missing after registering again: %v %v", got, err)
	}
}

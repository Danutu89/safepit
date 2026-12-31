package gateway

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Nodes are all nodes on record, as in the admin API.
func (s *Server) Nodes(ctx context.Context) ([]proto.AdminNode, error) {
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	active, err := s.cfg.Store.CountSandboxesByNode(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]proto.AdminNode, len(nodes))
	for i, n := range nodes {
		out[i] = adminNode(n, active[n.ID], time.Now())
	}
	slices.SortFunc(out, func(a, b proto.AdminNode) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// Replicas are the gateways with --ha that run on this store, this one among
// them; nil without --ha.
func (s *Server) Replicas(ctx context.Context) ([]store.Replica, error) {
	if !s.ha {
		return nil, nil
	}
	return s.replicaStore.ListReplicas(ctx, time.Now().UTC().Add(-replicaTTL))
}

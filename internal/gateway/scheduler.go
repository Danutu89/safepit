package gateway

import (
	"errors"
	"sort"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// ErrNoCapacity is returned when no node can take a sandbox.
var ErrNoCapacity = errors.New("scheduler: no ready node with free capacity")

// NodeTTL: a node without a heartbeat for this long is not scheduled on.
const NodeTTL = 3 * heartbeatInterval

// Pick chooses the node for a new sandbox: ready, not cordoned, heartbeat fresh,
// connected, below capacity, with the fewest active sandboxes (ties broken
// by id for determinism). runtime, when set, restricts the choice.
func Pick(nodes []store.Node, active map[string]int, connected func(id string) bool, runtime string, now time.Time) (store.Node, error) {
	var cands []store.Node
	for _, n := range nodes {
		if n.State != "ready" || n.Cordoned || now.Sub(n.LastHeartbeat) > NodeTTL {
			continue
		}
		if connected != nil && !connected(n.ID) {
			continue
		}
		if runtime != "" && n.Runtime != runtime {
			continue
		}
		if n.Capacity > 0 && active[n.ID] >= n.Capacity {
			continue
		}
		cands = append(cands, n)
	}
	if len(cands) == 0 {
		return store.Node{}, ErrNoCapacity
	}
	sort.Slice(cands, func(i, j int) bool {
		ai, aj := active[cands[i].ID], active[cands[j].ID]
		if ai != aj {
			return ai < aj
		}
		return cands[i].ID < cands[j].ID
	})
	return cands[0], nil
}

// PickFork chooses the destination node for a cross-node fork: a ready,
// fresh, connected node other than excludeID with spare capacity and the
// same runtime and cpu_template (a snapshot only restores on equal
// cpu_template). Like Pick it prefers the least-loaded node, ties broken by
// id for determinism.
func PickFork(nodes []store.Node, active map[string]int, connected func(id string) bool, runtimeName, cpuTemplate, excludeID string, now time.Time) (store.Node, error) {
	var cands []store.Node
	for _, n := range nodes {
		if n.ID == excludeID {
			continue
		}
		if n.State != "ready" || n.Cordoned || now.Sub(n.LastHeartbeat) > NodeTTL {
			continue
		}
		if connected != nil && !connected(n.ID) {
			continue
		}
		if n.Runtime != runtimeName || n.CPUTemplate != cpuTemplate {
			continue
		}
		if n.Capacity > 0 && active[n.ID] >= n.Capacity {
			continue
		}
		cands = append(cands, n)
	}
	if len(cands) == 0 {
		return store.Node{}, ErrNoCapacity
	}
	sort.Slice(cands, func(i, j int) bool {
		ai, aj := active[cands[i].ID], active[cands[j].ID]
		if ai != aj {
			return ai < aj
		}
		return cands[i].ID < cands[j].ID
	})
	return cands[0], nil
}

package store

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"
)

// Single-process versions of the coordination interfaces: enough for tests
// and dev with the memory/file store. HA requires a SQL store, because
// several processes need to share these rows.

func (m *Memory) RegisterReplica(ctx context.Context, r Replica, staleBefore time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now().UTC()
	}
	if r.HeartbeatAt.IsZero() {
		r.HeartbeatAt = r.StartedAt
	}
	for id, old := range m.replicas {
		if old.HeartbeatAt.Before(staleBefore) {
			m.dropReplica(id)
		}
	}
	m.replicas[r.ID] = r
	return nil
}

func (m *Memory) HeartbeatReplica(ctx context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.replicas[id]
	if !ok {
		return ErrNotFound
	}
	r.HeartbeatAt = at
	m.replicas[id] = r
	return nil
}

func (m *Memory) DrainReplica(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.replicas[id]
	if !ok {
		return ErrNotFound
	}
	r.Draining = true
	m.replicas[id] = r
	return nil
}

func (m *Memory) DeleteReplica(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropReplica(id)
	return nil
}

func (m *Memory) dropReplica(id string) {
	delete(m.replicas, id)
	m.dropRoutes(id)
	for _, open := range m.requests {
		delete(open, id)
	}
}

// dropRoutes removes a replica's node routes. The caller holds m.mu.
func (m *Memory) dropRoutes(replicaID string) {
	for nodeID, byReplica := range m.nodeRoutes {
		delete(byReplica, replicaID)
		if len(byReplica) == 0 {
			delete(m.nodeRoutes, nodeID)
		}
	}
}

func (m *Memory) ListReplicas(ctx context.Context, liveAfter time.Time) ([]Replica, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Replica{}
	for _, r := range m.replicas {
		if !r.HeartbeatAt.Before(liveAfter) {
			out = append(out, r)
		}
	}
	sortReplicas(out)
	return out, nil
}

func sortReplicas(rs []Replica) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rs[j].ID < rs[j-1].ID; j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
}

func (m *Memory) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[name]
	if ok && l.holder != holder && l.expires.After(now.UTC()) {
		return false, nil
	}
	m.leases[name] = memLease{holder: holder, expires: now.UTC().Add(ttl)}
	return true, nil
}

func (m *Memory) RenewLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[name]
	if !ok || l.holder != holder || !l.expires.After(now.UTC()) {
		return false, nil
	}
	l.expires = now.UTC().Add(ttl)
	m.leases[name] = l
	return true, nil
}

func (m *Memory) ReleaseLease(ctx context.Context, name, holder string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.leases[name]; ok && l.holder == holder {
		delete(m.leases, name)
	}
	return nil
}

func (m *Memory) CreateSandboxWithQuota(ctx context.Context, s Sandbox, q Quota) error {
	return m.CreateSandboxesWithQuota(ctx, []Sandbox{s}, q)
}

func (m *Memory) CreateSandboxesWithQuota(ctx context.Context, sbs []Sandbox, q Quota) error {
	if len(sbs) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.addSandboxes(sbs, q); err != nil {
		return err
	}
	return m.persist()
}

func (m *Memory) addSandboxes(sbs []Sandbox, q Quota) error {
	var have Live
	for _, old := range m.data.Sandboxes {
		if old.DeletedAt != nil || old.OwnerID != sbs[0].OwnerID || old.State == "lost" {
			continue
		}
		have.Owned++
		if old.APIKeyID == sbs[0].APIKeyID {
			have.Keyed++
		}
	}
	o := m.owner(sbs[0].OwnerID)
	have.Own, q.OnOwn = m.ownSandboxes(sbs[0].OwnerID), m.data.Nodes[sbs[0].NodeID].OwnerID != ""
	if err := q.checkNew(o, have, sbs); err != nil {
		return err
	}
	if o != nil {
		if err := o.Limits.checkStorage(m.useOfOwner(o.ID).storage()); err != nil {
			return err
		}
	}
	if err := m.startsLeft(o, len(sbs), q.now()); err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, s := range sbs {
		if _, ok := m.data.Sandboxes[s.ID]; ok || ids[s.ID] {
			return ErrConflict
		}
		if err := m.mayUseNode(s.NodeID, s.OwnerID); err != nil {
			return err
		}
		ids[s.ID] = true
	}
	m.addStarts(o, sbs, q.now())
	due := guardText(o.Guard()) != ""
	now := time.Now().UTC()
	for _, s := range sbs {
		s.GuardDue = due
		if s.CreatedAt.IsZero() {
			s.CreatedAt = now
		}
		s.UpdatedAt = now
		s.Metadata = maps.Clone(s.Metadata)
		m.setUses(&s, s.Uses)
		m.data.Sandboxes[s.ID] = s
		m.noteDisk(s.ID, now)
	}
	return nil
}

func (m *Memory) AllowRate(ctx context.Context, key string, now time.Time, windowSec int64, limit int) (bool, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	window := now.Unix() - now.Unix()%windowSec
	windows := m.rateWindows[key]
	if windows == nil {
		windows = map[int64]int{}
		m.rateWindows[key] = windows
	}
	windows[window]++
	// Prune windows older than a minute.
	for w := range windows {
		if w < window-60 {
			delete(windows, w)
		}
	}
	if windows[window] <= limit {
		return true, 0, nil
	}
	return false, int(window + windowSec - now.Unix()), nil
}

func (m *Memory) PruneRates(ctx context.Context, now time.Time, windowSec int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, windows := range m.rateWindows {
		maps.DeleteFunc(windows, func(w int64, _ int) bool { return w < now.Unix()-max(60, windowSec) })
		if len(windows) == 0 {
			delete(m.rateWindows, key)
		}
	}
	return nil
}

var (
	_ ReplicaStore      = (*Memory)(nil)
	_ LeaseStore        = (*Memory)(nil)
	_ SandboxQuotaStore = (*Memory)(nil)
	_ RateLimitStore    = (*Memory)(nil)
)

func (m *Memory) ReplaceNodeRoutes(ctx context.Context, replicaID string, routes map[string]int, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropRoutes(replicaID)
	for nodeID, conns := range routes {
		if conns < 0 {
			continue
		}
		if m.nodeRoutes[nodeID] == nil {
			m.nodeRoutes[nodeID] = map[string]memRoute{}
		}
		m.nodeRoutes[nodeID][replicaID] = memRoute{conns: conns, updatedAt: now}
	}
	return nil
}

func (m *Memory) DeleteNodeRoutes(ctx context.Context, replicaID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropRoutes(replicaID)
	return nil
}

func (m *Memory) ListNodeRoutes(ctx context.Context, nodeID, excludeReplicaID string, liveAfter, routeAfter time.Time) ([]Replica, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Replica{}
	for replicaID, rt := range m.nodeRoutes[nodeID] {
		if replicaID == excludeReplicaID || rt.updatedAt.Before(routeAfter) {
			continue
		}
		rp, ok := m.replicas[replicaID]
		if !ok || rp.HeartbeatAt.Before(liveAfter) {
			continue
		}
		rp.Busy = rt.conns == 0
		rp.Version, rp.Host, rp.Instance = "", "", ""
		out = append(out, rp)
	}
	last := func(yes bool) int {
		if yes {
			return 1
		}
		return 0
	}
	slices.SortFunc(out, func(a, b Replica) int {
		return cmp.Or(last(a.Draining)-last(b.Draining), last(a.Busy)-last(b.Busy), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}

var _ NodeRouteStore = (*Memory)(nil)

func (m *Memory) GetSetting(ctx context.Context, key string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.settings[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (m *Memory) SetSettingIfAbsent(ctx context.Context, key, value string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.settings[key]; ok {
		return false, nil
	}
	m.settings[key] = value
	return true, nil
}

func (m *Memory) SetSetting(ctx context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings[key] = value
	return nil
}

func (m *Memory) SwapSetting(ctx context.Context, key, oldValue, newValue string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.settings[key]; !ok || v != oldValue {
		return false, nil
	}
	m.settings[key] = newValue
	return true, nil
}

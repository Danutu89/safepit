package store

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// Memory is an in-memory Store. With Path set, every write is persisted to
// a JSON file (atomic rename) and loaded back on open: enough for `Safepit
// server` on a single VPS. It is not meant for concurrent gateways.
type Memory struct {
	path string

	mu        sync.RWMutex
	data      memData
	nextUsage int64

	// Single-process coordination state (not persisted): replicas, leader
	// leases and rate-limit windows. HA needs the SQL stores.
	replicas    map[string]Replica
	leases      map[string]memLease
	rateWindows map[string]map[int64]int
	nodeRoutes  map[string]map[string]memRoute // node id -> replica id -> route
	settings    map[string]string
	requests    map[string]map[string]int // open requests: owner id -> replica id -> how many
	traffic     map[string]trafficBucket  // by owner, see TakeTraffic

	browserTokens map[string]memBrowserToken // by hash: browser_tokens.go
	keyActivity   []KeyActivity              // as they came: key_activity.go
}

type memRoute struct {
	conns     int
	updatedAt time.Time
}

type memLease struct {
	holder  string
	expires time.Time
}

type memData struct {
	Version      int                       `json:"version,omitempty"`
	APIKeys      map[string]APIKey         `json:"api_keys"` // by hash
	Nodes        map[string]Node           `json:"nodes"`
	Templates    map[string]Template       `json:"templates"`
	Sandboxes    map[string]Sandbox        `json:"sandboxes"`
	Usage        []UsageEvent              `json:"usage_events"`
	JoinTokens   map[string]JoinToken      `json:"join_tokens,omitempty"`
	Secrets      []Secret                  `json:"secrets,omitempty"`
	AuthProfiles []AuthProfile             `json:"auth_profiles,omitempty"`
	Webhooks     []Webhook                 `json:"webhooks,omitempty"`
	Deliveries   []Delivery                `json:"webhook_deliveries,omitempty"`
	DeliverySeq  int64                     `json:"webhook_delivery_seq,omitempty"`
	Calls        map[string]IdempotentCall `json:"idempotent_calls,omitempty"`
	Snapshots    []Snapshot                `json:"snapshots,omitempty"`
	AdminTokens  []AdminToken              `json:"admin_tokens,omitempty"`
	Owners       map[string]Owner          `json:"owners,omitempty"`
	UsageHours   []usageRow                `json:"usage_hours,omitempty"`
	// DiskSpans, by sandbox: disk_usage.go.
	DiskSpans map[string][]diskSpan `json:"disk_spans,omitempty"`
	// UsageKeptFrom is the setting usageKeptFrom of the SQL stores.
	UsageKeptFrom int64 `json:"usage_kept_from,omitempty"`
	// Events and the row of event_stream: events.go.
	Events       []Event `json:"events,omitempty"`
	EventLast    int64   `json:"event_last,omitempty"`
	EventsPruned int64   `json:"events_pruned,omitempty"`
	// Queue: queue.go.
	Queue map[string]QueuedSandbox `json:"queue,omitempty"`
	// Moves, by sandbox: moves.go.
	Moves map[string]MoveRequest `json:"moves,omitempty"`
	// SnapshotKeys, by kind and id: snapshot_keys.go.
	SnapshotKeys map[string]snapshotKey `json:"snapshot_keys,omitempty"`
	// SecretUses, by sandbox: secret_uses.go.
	SecretUses map[string][]SecretUse `json:"secret_uses,omitempty"`
	// AgentDefaults: agent_accounts.go.
	AgentDefaults map[string]string `json:"agent_defaults,omitempty"`
	// AccessRequests: access_requests.go.
	AccessRequests []AccessRequest `json:"access_requests,omitempty"`
	// Starts: guards.go.
	Starts []Start `json:"starts,omitempty"`
}

// memVersion is the version of the state files written now. Files from before
// it still have the built-in template's old size.
const memVersion = 1

// NewMemory returns an empty, non-persistent store.
func NewMemory() *Memory {
	return &Memory{
		data: memData{
			Version:    memVersion,
			APIKeys:    map[string]APIKey{},
			Nodes:      map[string]Node{},
			Templates:  map[string]Template{},
			Sandboxes:  map[string]Sandbox{},
			JoinTokens: map[string]JoinToken{},
		},
		replicas:    map[string]Replica{},
		leases:      map[string]memLease{},
		rateWindows: map[string]map[int64]int{},
		nodeRoutes:  map[string]map[string]memRoute{},
		settings:    map[string]string{},

		browserTokens: map[string]memBrowserToken{},
	}
}

// OpenFile returns a store persisted to path (created if missing).
func OpenFile(path string) (*Memory, error) {
	m := NewMemory()
	m.path = path
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	m.data = memData{}
	if err := json.Unmarshal(b, &m.data); err != nil {
		return nil, err
	}
	normalizeMemData(&m.data)
	for _, e := range m.data.Usage {
		if e.ID > m.nextUsage {
			m.nextUsage = e.ID
		}
	}
	for id := range m.data.Sandboxes { // one from before there were spans
		m.noteDisk(id, time.Now())
	}
	return m, nil
}

// persist must be called with mu held for writing.
func (m *Memory) persist() error {
	if m.path == "" {
		return nil
	}
	b, err := json.Marshal(m.data)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o755); err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func (m *Memory) CreateAPIKey(ctx context.Context, k APIKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data.APIKeys[k.Hash]; ok {
		return ErrConflict
	}
	for _, old := range m.data.APIKeys {
		if old.ID == k.ID {
			return ErrConflict
		}
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	m.data.APIKeys[k.Hash] = k
	return m.persist()
}

func (m *Memory) LookupAPIKey(ctx context.Context, hash string) (APIKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	k, ok := m.data.APIKeys[hash]
	if !ok || k.RevokedAt != nil {
		return APIKey{}, ErrNotFound
	}
	k.Owner = m.owner(k.OwnerID)
	return k, nil
}

func (m *Memory) GetAPIKey(ctx context.Context, id string) (APIKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, k := range m.data.APIKeys {
		if k.ID == id {
			return k, nil
		}
	}
	return APIKey{}, ErrNotFound
}

func (m *Memory) ListAPIKeys(ctx context.Context) ([]APIKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]APIKey, 0, len(m.data.APIKeys))
	for _, k := range m.data.APIKeys {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (m *Memory) RevokeAPIKey(ctx context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, k := range m.data.APIKeys {
		if k.ID != id {
			continue
		}
		if k.RevokedAt != nil {
			return nil
		}
		at = at.UTC()
		k.RevokedAt = &at
		m.data.APIKeys[h] = k
		return m.persist()
	}
	return ErrNotFound
}

func (m *Memory) SetAPIKeyPolicy(ctx context.Context, id, policy string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, k := range m.data.APIKeys {
		if k.ID == id {
			k.Policy = policy
			m.data.APIKeys[h] = k
			return m.persist()
		}
	}
	return ErrNotFound
}

func (m *Memory) UpsertNode(ctx context.Context, n Node) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.putNode(n); err != nil {
		return err
	}
	return m.persist()
}

// putNode is for who holds m.mu, and persists.
func (m *Memory) putNode(n Node) error {
	old, ok := m.data.Nodes[n.ID]
	if ok && old.OwnerID != n.OwnerID {
		return ErrConflict
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = old.CreatedAt
	}
	n.Cordoned, n.Sleep, n.Labels = old.Cordoned, old.Sleep, keepLabels(old.Labels, n.Labels)
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}
	m.data.Nodes[n.ID] = n
	return nil
}

func (m *Memory) GetNode(ctx context.Context, id string) (Node, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, ok := m.data.Nodes[id]
	if !ok {
		return Node{}, ErrNotFound
	}
	return n, nil
}

func (m *Memory) ListNodes(ctx context.Context) ([]Node, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Node, 0, len(m.data.Nodes))
	for _, n := range m.data.Nodes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *Memory) UpsertTemplate(ctx context.Context, t Template) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, old := range m.data.Templates {
		if old.Name == t.Name && old.ID != t.ID {
			return ErrConflict
		}
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	m.data.Templates[t.ID] = t
	return m.persist()
}

// CreateTemplateIfAbsent inserts t unless a template with the same id or
// name exists; existing rows are never overwritten.
func (m *Memory) CreateTemplateIfAbsent(ctx context.Context, t Template) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data.Templates[t.ID]; ok {
		return nil
	}
	for _, old := range m.data.Templates {
		if old.Name == t.Name {
			return nil
		}
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	m.data.Templates[t.ID] = t
	return m.persist()
}

func (m *Memory) GetTemplate(ctx context.Context, id string) (Template, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.data.Templates[id]
	if !ok {
		return Template{}, ErrNotFound
	}
	return t, nil
}

func (m *Memory) ListTemplates(ctx context.Context) ([]Template, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Template, 0, len(m.data.Templates))
	for _, t := range m.data.Templates {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *Memory) CreateSandbox(ctx context.Context, s Sandbox) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data.Sandboxes[s.ID]; ok {
		return ErrConflict
	}
	if err := m.mayUseNode(s.NodeID, s.OwnerID); err != nil {
		return err
	}
	now := time.Now().UTC()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	s.Metadata = maps.Clone(s.Metadata)
	m.setUses(&s, s.Uses)
	m.data.Sandboxes[s.ID] = s
	m.noteDisk(s.ID, now)
	return m.persist()
}

func (m *Memory) GetSandbox(ctx context.Context, id string) (Sandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return Sandbox{}, ErrNotFound
	}
	s.Metadata = maps.Clone(s.Metadata)
	return m.withOwner(s), nil
}

func (m *Memory) GetSandboxes(ctx context.Context, ids []string) ([]Sandbox, error) {
	out := []Sandbox{}
	for _, id := range ids {
		if sb, err := m.GetSandbox(ctx, id); err == nil {
			out = append(out, sb)
		}
	}
	return out, nil
}

func (m *Memory) UpdateSandbox(ctx context.Context, s Sandbox, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updateSandbox(s, evs...)
}

func (m *Memory) updateSandbox(s Sandbox, evs ...Event) error {
	old, ok := m.data.Sandboxes[s.ID]
	if !ok || old.DeletedAt != nil {
		return ErrNotFound
	}
	if err := m.mayUseNode(s.NodeID, s.OwnerID); err != nil {
		return err
	}
	s.CreatedAt = old.CreatedAt
	s.APIKeyID, s.EgressPolicy, s.StateReason, s.AgentAuth = old.APIKeyID, old.EgressPolicy, old.StateReason, old.AgentAuth
	s.IdlePauseSec, s.IdleDeleteSec, s.DesktopLinkGen, s.ExpiresAt = old.IdlePauseSec, old.IdleDeleteSec, old.DesktopLinkGen, old.ExpiresAt
	s.VCPUs, s.MemoryMiB, s.DiskMiB, s.StoredBytes, s.FromSnapshot = old.VCPUs, old.MemoryMiB, old.DiskMiB, old.StoredBytes, old.FromSnapshot
	s.Suspended, s.ToldState, s.ToldAt, s.Name = old.Suspended, old.ToldState, old.ToldAt, old.Name
	s.Uses, s.SecretState = nil, old.SecretState
	s.Run, s.EndReason = old.Run, old.EndReason
	if s.Moves != old.Moves {
		s.NodeID, s.State = old.NodeID, old.State
	}
	s.MoveID, s.MoveTo, s.Moves = old.MoveID, old.MoveTo, old.Moves
	s.Sleep, s.SleepN = old.Sleep, old.SleepN
	if s.GuardDue = old.GuardDue; s.NodeID != old.NodeID {
		s.Suspended, s.GuardDue = "", true
	}
	s.UpdatedAt = time.Now().UTC()
	s.Metadata = maps.Clone(s.Metadata)
	m.data.Sandboxes[s.ID] = s
	m.noteDisk(s.ID, s.UpdatedAt)
	m.addEvents(evs...)
	return m.persist()
}

func (m *Memory) ChangeSandbox(ctx context.Context, id string, c SandboxChange) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil || s.State == "error" || c.Expires && s.ExpiresAt != nil && !s.ExpiresAt.After(time.Now()) {
		return ErrNotFound
	}
	if c.Name != nil {
		s.Name = *c.Name
	}
	if c.Expires {
		s.ExpiresAt, s.EndReason = c.ExpiresAt, ""
	}
	if c.IdlePauseSec != nil {
		s.IdlePauseSec, s.GuardDue = *c.IdlePauseSec, true
	}
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	return m.persist()
}

func (m *Memory) SetSandboxEgress(ctx context.Context, id, policy string, uses ...SecretUse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return ErrNotFound
	}
	s.EgressPolicy = policy
	m.setUses(&s, uses)
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	return m.persist()
}

func (m *Memory) RevokeDesktopLinks(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return ErrNotFound
	}
	s.DesktopLinkGen++
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	return m.persist()
}

func (m *Memory) ListSandboxes(ctx context.Context, ownerID string) ([]Sandbox, error) {
	out := m.sandboxes(func(s Sandbox) bool { return ownerID == "" || s.OwnerID == ownerID })
	sort.Slice(out, func(i, j int) bool { return out[i].cursor().before(out[j].cursor()) })
	return out, nil
}

func (m *Memory) ListSandboxPage(ctx context.Context, q SandboxPage) ([]Sandbox, error) {
	out := m.sandboxes(func(s Sandbox) bool {
		return s.OwnerID == q.OwnerID && (q.APIKeyID == "" || s.APIKeyID == q.APIKeyID) && s.HasMetadata(q.Metadata) &&
			(q.After.ID == "" || q.After.before(s.cursor()))
	})
	sort.Slice(out, func(i, j int) bool { return out[i].cursor().before(out[j].cursor()) })
	return out[:min(len(out), q.Limit)], nil
}

func (m *Memory) ListNodeSandboxes(ctx context.Context, nodeID string) ([]Sandbox, error) {
	return m.sandboxes(func(s Sandbox) bool { return nodeID != "" && s.NodeID == nodeID }), nil
}

func (m *Memory) NoteStates(ctx context.Context, nodeID string, states map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for id, state := range states {
		s, ok := m.data.Sandboxes[id]
		if !ok || s.NodeID != nodeID || s.slept(state) == "" {
			continue
		}
		s.State, s.UpdatedAt, changed = state, time.Now().UTC(), true
		m.data.Sandboxes[id] = s
	}
	if !changed {
		return nil
	}
	return m.persist()
}

func (m *Memory) LoadByNode(ctx context.Context) (map[string]NodeLoad, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]NodeLoad{}
	for _, s := range m.data.Sandboxes {
		if s.DeletedAt != nil || s.NodeID == "" || s.State == "lost" {
			continue
		}
		for _, id := range []string{s.NodeID, s.MoveTo} {
			if id != "" {
				out[id] = out[id].with(s.State, 1, proto.RoomOf(s.VCPUs, s.MemoryMiB))
			}
		}
	}
	return out, nil
}

func (m *Memory) EgressByNode(ctx context.Context) (map[string]int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]int64{}
	for _, s := range m.data.Sandboxes {
		if r := m.data.Owners[s.OwnerID].Limits.EgressRate; r != nil && s.DeletedAt == nil && s.NodeID != "" && s.State == "running" {
			out[s.NodeID] += r.BytesPerSec
		}
	}
	return out, nil
}

// with is l and n more sandboxes in one state, which would take room together
// if they ran.
func (l NodeLoad) with(state string, n int, room proto.Room) NodeLoad {
	l.Sandboxes += n
	if state != "hibernated" {
		l.Taken = l.Taken.Plus(room)
	}
	if state == "creating" {
		l.Starting += n
		l.StartingRoom = l.StartingRoom.Plus(room)
	}
	return l
}

// HasMetadata reports whether every key of want is in the metadata of s, with
// the same value.
func (s Sandbox) HasMetadata(want map[string]string) bool {
	for k, v := range want {
		if got, ok := s.Metadata[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func (s Sandbox) cursor() SandboxCursor { return SandboxCursor{CreatedAt: s.CreatedAt, ID: s.ID} }

func (c SandboxCursor) before(o SandboxCursor) bool {
	if c.CreatedAt.Equal(o.CreatedAt) {
		return c.ID < o.ID
	}
	return c.CreatedAt.Before(o.CreatedAt)
}

// sandboxes copies the live ones that want accepts.
func (m *Memory) sandboxes(want func(Sandbox) bool) []Sandbox {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Sandbox
	for _, s := range m.data.Sandboxes {
		if s.DeletedAt == nil && want(s) {
			s.Metadata = maps.Clone(s.Metadata)
			out = append(out, m.withOwner(s))
		}
	}
	return out
}

// DeleteSandbox soft-deletes (the row stays for usage history).
func (m *Memory) DeleteSandbox(ctx context.Context, id string, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return ErrNotFound
	}
	now := time.Now().UTC()
	s.DeletedAt = &now
	s.State = "destroyed"
	s.UpdatedAt = now
	m.data.Sandboxes[id] = s
	m.noteDisk(id, now)
	maps.DeleteFunc(m.data.APIKeys, func(_ string, k APIKey) bool { return id != "" && k.SandboxID == id })
	m.dropAccessRequests(id)
	delete(m.data.Queue, id)
	m.addEvents(evs...)
	return m.persist()
}

func (m *Memory) MarkSandboxLost(ctx context.Context, id, reason string, evs ...Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return false, nil
	}
	switch s.State {
	case "running", "paused", "hibernated":
	default:
		return false, nil
	}
	s.State, s.StateReason = "lost", reason
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	m.noteDisk(id, s.UpdatedAt)
	m.addEvents(evs...)
	return true, m.persist()
}

func (m *Memory) AppendUsage(ctx context.Context, e UsageEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextUsage++
	e.ID = m.nextUsage
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	if e.Quantity == 0 {
		e.Quantity = 1
	}
	m.data.Usage = append(m.data.Usage, e)
	return m.persist()
}

func (m *Memory) AppendUsageAgain(ctx context.Context, e UsageEvent) error {
	m.mu.RLock()
	there := slices.ContainsFunc(m.data.Usage, func(old UsageEvent) bool {
		return old.SandboxID == e.SandboxID && old.OwnerID == e.OwnerID && old.Kind == e.Kind && old.At.Equal(e.At)
	})
	m.mu.RUnlock()
	if there {
		return nil
	}
	return m.AppendUsage(ctx, e)
}

func (m *Memory) ListUsage(ctx context.Context, sandboxID string) ([]UsageEvent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []UsageEvent
	for _, e := range m.data.Usage {
		if sandboxID == "" || e.SandboxID == sandboxID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *Memory) Close() error { return nil }

var _ Store = (*Memory)(nil)

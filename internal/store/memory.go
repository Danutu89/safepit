package store

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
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
	Version      int                  `json:"version,omitempty"`
	APIKeys      map[string]APIKey    `json:"api_keys"` // by hash
	Nodes        map[string]Node      `json:"nodes"`
	Templates    map[string]Template  `json:"templates"`
	Sandboxes    map[string]Sandbox   `json:"sandboxes"`
	Usage        []UsageEvent         `json:"usage_events"`
	JoinTokens   map[string]JoinToken `json:"join_tokens,omitempty"`
	Secrets      []Secret             `json:"secrets,omitempty"`
	AuthProfiles []AuthProfile        `json:"auth_profiles,omitempty"`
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
	if old, ok := m.data.Nodes[n.ID]; ok && n.CreatedAt.IsZero() {
		n.CreatedAt = old.CreatedAt
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}
	m.data.Nodes[n.ID] = n
	return m.persist()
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
	now := time.Now().UTC()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	s.Metadata = maps.Clone(s.Metadata)
	m.data.Sandboxes[s.ID] = s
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
	return s, nil
}

func (m *Memory) UpdateSandbox(ctx context.Context, s Sandbox) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.data.Sandboxes[s.ID]
	if !ok || old.DeletedAt != nil {
		return ErrNotFound
	}
	s.CreatedAt = old.CreatedAt
	s.APIKeyID, s.EgressPolicy, s.StateReason, s.AgentAuth = old.APIKeyID, old.EgressPolicy, old.StateReason, old.AgentAuth
	s.IdlePauseSec, s.IdleDeleteSec = old.IdlePauseSec, old.IdleDeleteSec
	s.UpdatedAt = time.Now().UTC()
	s.Metadata = maps.Clone(s.Metadata)
	m.data.Sandboxes[s.ID] = s
	return m.persist()
}

func (m *Memory) SetSandboxEgress(ctx context.Context, id, policy string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return ErrNotFound
	}
	s.EgressPolicy = policy
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	return m.persist()
}

func (m *Memory) ListSandboxes(ctx context.Context, ownerID string) ([]Sandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Sandbox
	for _, s := range m.data.Sandboxes {
		if s.DeletedAt == nil && (ownerID == "" || s.OwnerID == ownerID) {
			s.Metadata = maps.Clone(s.Metadata)
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// DeleteSandbox soft-deletes (the row stays for usage history).
func (m *Memory) DeleteSandbox(ctx context.Context, id string) error {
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
	maps.DeleteFunc(m.data.APIKeys, func(_ string, k APIKey) bool { return id != "" && k.SandboxID == id })
	return m.persist()
}

func (m *Memory) MarkSandboxLost(ctx context.Context, id, reason string) (bool, error) {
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

package store

import (
	"context"
	"sort"
	"time"
)

func (m *Memory) CreateJoinToken(ctx context.Context, t JoinToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data.JoinTokens == nil {
		m.data.JoinTokens = map[string]JoinToken{}
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	if _, ok := m.data.JoinTokens[t.ID]; ok {
		return ErrConflict
	}
	for _, old := range m.data.JoinTokens {
		if old.TokenHash == t.TokenHash {
			return ErrConflict
		}
	}
	cp := t
	cp.ExpiresAt = cloneTimePtr(t.ExpiresAt)
	cp.RevokedAt = cloneTimePtr(t.RevokedAt)
	m.data.JoinTokens[t.ID] = cp
	return m.persist()
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func (m *Memory) GetJoinToken(ctx context.Context, id string) (JoinToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.data.JoinTokens[id]
	if !ok {
		return JoinToken{}, ErrNotFound
	}
	return t, nil
}

func (m *Memory) GetJoinTokenByHash(ctx context.Context, hash string) (JoinToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, t := range m.data.JoinTokens {
		if t.TokenHash == hash {
			return t, nil
		}
	}
	return JoinToken{}, ErrNotFound
}

func (m *Memory) ListJoinTokens(ctx context.Context) ([]JoinToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]JoinToken, 0, len(m.data.JoinTokens))
	for _, t := range m.data.JoinTokens {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (m *Memory) RevokeJoinToken(ctx context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.data.JoinTokens[id]
	if !ok {
		return ErrNotFound
	}
	if t.RevokedAt == nil {
		if at.IsZero() {
			at = time.Now().UTC()
		}
		v := at.UTC()
		t.RevokedAt = &v
		m.data.JoinTokens[id] = t
		return m.persist()
	}
	return nil
}

func (m *Memory) ConsumeJoinToken(ctx context.Context, hash string, now time.Time) (JoinToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.consumeJoinToken(hash, now)
	if err != nil {
		return JoinToken{}, err
	}
	if err := m.persist(); err != nil {
		return JoinToken{}, err
	}
	return t, nil
}

// consumeJoinToken is for who holds m.mu, and persists.
func (m *Memory) consumeJoinToken(hash string, now time.Time) (JoinToken, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	for id, t := range m.data.JoinTokens {
		if t.TokenHash != hash {
			continue
		}
		if t.RevokedAt != nil {
			return JoinToken{}, ErrJoinTokenInvalid
		}
		if t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
			return JoinToken{}, ErrJoinTokenInvalid
		}
		if t.MaxUses > 0 && t.Uses >= t.MaxUses {
			return JoinToken{}, ErrJoinTokenInvalid
		}
		t.Uses++
		m.data.JoinTokens[id] = t
		return t, nil
	}
	return JoinToken{}, ErrJoinTokenInvalid
}

var _ JoinTokenStore = (*Memory)(nil)

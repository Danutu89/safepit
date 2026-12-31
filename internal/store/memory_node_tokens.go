package store

import (
	"context"
	"time"
)

func (m *Memory) RevokeNodeToken(ctx context.Context, id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.data.Nodes[id]
	if !ok {
		return ErrNotFound
	}
	n.TokenHash = ""
	n.TokenEnc = ""
	n.PendingTokenHash = ""
	n.PendingTokenEnc = ""
	n.PendingTokenIssuedAt = time.Time{}
	n.TokenRotate = false
	n.State = "revoked"
	n.LastHeartbeat = time.Unix(1, 0).UTC()
	m.data.Nodes[id] = n
	delete(m.nodeRoutes, id)
	return m.persist()
}

func (m *Memory) RequestNodeTokenRotation(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.data.Nodes[id]
	if !ok {
		return ErrNotFound
	}
	n.TokenRotate = true
	m.data.Nodes[id] = n
	return m.persist()
}

func (m *Memory) ClearNodeTokenRotation(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n, ok := m.data.Nodes[id]; ok && n.TokenRotate {
		n.TokenRotate = false
		m.data.Nodes[id] = n
		return m.persist()
	}
	return nil
}

func (m *Memory) UpsertNodeIfNotRevoked(ctx context.Context, n, read Node) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.data.Nodes[n.ID]; ok {
		if old.State == "revoked" || old.OwnerID != n.OwnerID || old.TokenHash != read.TokenHash || old.PendingTokenHash != read.PendingTokenHash {
			return false, nil
		}
		if n.CreatedAt.IsZero() {
			n.CreatedAt = old.CreatedAt
		}
		if old.TokenRotate {
			n.TokenRotate = true
		}
		n.Cordoned, n.Sleep, n.Labels = old.Cordoned, old.Sleep, keepLabels(old.Labels, n.Labels)
	} else if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now().UTC()
	}
	m.data.Nodes[n.ID] = n
	if err := m.persist(); err != nil {
		return false, err
	}
	return true, nil
}

var _ NodeTokenStore = (*Memory)(nil)

package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
)

// DeletedStore finds the sandboxes that are gone, for as long as their rows are
// kept (HistoryStore).
type DeletedStore interface {
	// GetDeletedSandbox is ErrNotFound for a sandbox that is still there.
	GetDeletedSandbox(ctx context.Context, id string) (Sandbox, error)
}

var (
	_ DeletedStore = (*SQL)(nil)
	_ DeletedStore = (*Memory)(nil)
)

// GetDeletedSandbox implements DeletedStore.
func (s *SQL) GetDeletedSandbox(ctx context.Context, id string) (Sandbox, error) {
	sb, err := scanSandbox(s.queryRow(ctx, "SELECT "+selectSandboxCols+" FROM sandboxes WHERE id = ? AND deleted_at IS NOT NULL", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Sandbox{}, ErrNotFound
	}
	return sb, err
}

// GetDeletedSandbox implements DeletedStore.
func (m *Memory) GetDeletedSandbox(ctx context.Context, id string) (Sandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt == nil {
		return Sandbox{}, ErrNotFound
	}
	s.Metadata = maps.Clone(s.Metadata)
	return m.withOwner(s), nil
}

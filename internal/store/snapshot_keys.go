package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The keys that snapshots in a bucket are encrypted with
// (docs/design/SEALED-SNAPSHOTS.md). The store has them as the gateway made them:
// encrypted, for one sandbox or snapshot.

// Kinds of a SnapshotKey.
const (
	KeyOfSandbox  = "sandbox"
	KeyOfSnapshot = "snapshot"
)

// SnapshotKeyStore has those keys.
type SnapshotKeyStore interface {
	// AddSnapshotKey stores a value, unless there is one, and returns the one that
	// is there then: whoever makes a key at the same time gets the same.
	AddSnapshotKey(ctx context.Context, kind, id, value string) (string, error)
	// GetSnapshotKey returns ErrNotFound if there is none.
	GetSnapshotKey(ctx context.Context, kind, id string) (string, error)
	// PruneSnapshotKeys deletes the keys from before that whose sandbox or snapshot
	// is no more. What may be left in the bucket can't be read after it.
	PruneSnapshotKeys(ctx context.Context, before time.Time) error
}

type snapshotKey struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
}

func (m *Memory) AddSnapshotKey(ctx context.Context, kind, id, value string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k, ok := m.data.SnapshotKeys[kind+"/"+id]; ok {
		return k.Value, nil
	}
	if m.data.SnapshotKeys == nil {
		m.data.SnapshotKeys = map[string]snapshotKey{}
	}
	m.data.SnapshotKeys[kind+"/"+id] = snapshotKey{kind, id, value, time.Now().UTC()}
	if err := m.persist(); err != nil {
		delete(m.data.SnapshotKeys, kind+"/"+id) // nobody may use a key that is not kept
		return "", err
	}
	return value, nil
}

func (m *Memory) GetSnapshotKey(ctx context.Context, kind, id string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	k, ok := m.data.SnapshotKeys[kind+"/"+id]
	if !ok {
		return "", ErrNotFound
	}
	return k.Value, nil
}

func (m *Memory) PruneSnapshotKeys(ctx context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	needed := map[string]bool{}
	for id, sb := range m.data.Sandboxes {
		needed[KeyOfSandbox+"/"+id] = sb.DeletedAt == nil
	}
	for _, sn := range m.data.Snapshots {
		needed[KeyOfSnapshot+"/"+sn.ID] = true
	}
	n := len(m.data.SnapshotKeys)
	for ref, k := range m.data.SnapshotKeys {
		if !needed[ref] && k.CreatedAt.Before(before) {
			delete(m.data.SnapshotKeys, ref)
		}
	}
	if len(m.data.SnapshotKeys) == n {
		return nil
	}
	return m.persist()
}

const insertSnapshotKey = "INSERT INTO snapshot_keys (kind, id, value, created_at) VALUES (?, ?, ?, ?) ON CONFLICT (kind, id) DO NOTHING"

func (s *SQL) AddSnapshotKey(ctx context.Context, kind, id, value string) (string, error) {
	if _, err := s.exec(ctx, insertSnapshotKey, kind, id, value, s.timeArg(time.Now().UTC())); err != nil {
		return "", err
	}
	return s.GetSnapshotKey(ctx, kind, id)
}

func (s *SQL) GetSnapshotKey(ctx context.Context, kind, id string) (string, error) {
	var value string
	err := s.queryRow(ctx, "SELECT value FROM snapshot_keys WHERE kind = ? AND id = ?", kind, id).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return value, err
}

func (s *SQL) PruneSnapshotKeys(ctx context.Context, before time.Time) error {
	_, err := s.exec(ctx, `DELETE FROM snapshot_keys WHERE created_at < ? AND (
		(kind = 'sandbox' AND NOT EXISTS (SELECT 1 FROM sandboxes WHERE sandboxes.id = snapshot_keys.id AND deleted_at IS NULL))
		OR (kind = 'snapshot' AND NOT EXISTS (SELECT 1 FROM snapshots WHERE snapshots.id = snapshot_keys.id)))`, s.timeArg(before))
	return err
}

// snapshotKeysSchema is migration 44.
func snapshotKeysSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `CREATE TABLE IF NOT EXISTS snapshot_keys (
	kind       TEXT NOT NULL,
	id         TEXT NOT NULL,
	value      TEXT NOT NULL,
	created_at ` + at + ` NOT NULL,
	PRIMARY KEY (kind, id)
)`
}

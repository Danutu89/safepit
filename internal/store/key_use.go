package store

import "context"

const keyUseQuery = "SELECT COUNT(*) FROM sandboxes WHERE api_key_id = ? AND owner_id = ? AND deleted_at IS NULL AND state <> 'lost'"

func (s *SQL) CountKeySandboxes(ctx context.Context, ownerID, keyID string) (n int, err error) {
	err = s.queryRow(ctx, keyUseQuery, keyID, ownerID).Scan(&n)
	return n, err
}

func (m *Memory) CountKeySandboxes(ctx context.Context, ownerID, keyID string) (n int, err error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.data.Sandboxes {
		if s.OwnerID == ownerID && s.APIKeyID == keyID && s.DeletedAt == nil && s.State != "lost" {
			n++
		}
	}
	return n, nil
}

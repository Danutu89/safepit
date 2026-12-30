package store

import (
	"context"
	"time"
)

func (m *Memory) SetSandboxIngress(ctx context.Context, id, ingress string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return ErrNotFound
	}
	s.Ingress, s.UpdatedAt = ingress, time.Now().UTC()
	m.data.Sandboxes[id] = s
	return m.persist()
}

func (s *SQL) SetSandboxIngress(ctx context.Context, id, ingress string) error {
	return affected(s.exec(ctx, "UPDATE sandboxes SET ingress = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL",
		ingress, s.timeArg(time.Now().UTC()), id))
}

func ingressSchema(pg bool) string {
	add := "ADD COLUMN"
	if pg {
		add += " IF NOT EXISTS"
	}
	return "ALTER TABLE sandboxes " + add + " ingress TEXT NOT NULL DEFAULT ''"
}

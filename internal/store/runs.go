package store

import (
	"context"
	"time"
)

// EndExited is the EndReason of a sandbox that ends because the command that it
// was made for has ended.
const EndExited = "exited"

// RunChange is what SetSandboxRun writes.
type RunChange struct {
	From, To string // Sandbox.Run, before and after
	// End, when set, is when the sandbox ends for it. An earlier end stays.
	End    *time.Time
	Events []Event
}

func (m *Memory) SetSandboxRun(ctx context.Context, id string, c RunChange) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil || s.Run != c.From {
		return ErrNotFound
	}
	s.Run = c.To
	if c.End != nil && (s.ExpiresAt == nil || s.ExpiresAt.After(*c.End)) {
		s.ExpiresAt, s.EndReason = c.End, EndExited
	}
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	m.addEvents(c.Events...)
	return m.persist()
}

func (s *SQL) SetSandboxRun(ctx context.Context, id string, c RunChange) error {
	set, args := "run = ?, updated_at = ?", []any{c.To, s.timeArg(time.Now().UTC())}
	if c.End != nil {
		end := s.timeArg(*c.End)
		set += `, end_reason = CASE WHEN expires_at IS NULL OR expires_at > ? THEN '` + EndExited + `' ELSE end_reason END,
			expires_at = CASE WHEN expires_at IS NULL OR expires_at > ? THEN ? ELSE expires_at END`
		args = append(args, end, end, end)
	}
	return s.changeWith(ctx, c.Events, "UPDATE sandboxes SET "+set+" WHERE id = ? AND deleted_at IS NULL AND run = ?", append(args, id, c.From)...)
}

func runsSchema(pg bool) string {
	add := "ADD COLUMN"
	if pg {
		add += " IF NOT EXISTS"
	}
	return `
ALTER TABLE sandboxes ` + add + ` run TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ` + add + ` end_reason TEXT NOT NULL DEFAULT '';
`
}

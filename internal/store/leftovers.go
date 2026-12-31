package store

import (
	"context"
	"slices"
	"time"
)

// LeftoverStore tells what may go from a bucket that has things of many sandboxes.
type LeftoverStore interface {
	// DeletedSandboxes returns those of ids that were deleted before that. One that
	// the database doesn't know is not among them: it may be of another
	// installation, or newer than the backup this database is from. A deleted
	// sandbox never comes back, so the answer stays true.
	DeletedSandboxes(ctx context.Context, ids []string, before time.Time) ([]string, error)
}

func (m *Memory) DeletedSandboxes(ctx context.Context, ids []string, before time.Time) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for _, id := range ids {
		if sb, ok := m.data.Sandboxes[id]; ok && sb.DeletedAt != nil && sb.DeletedAt.Before(before) {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *SQL) DeletedSandboxes(ctx context.Context, ids []string, before time.Time) ([]string, error) {
	var out []string
	for some := range slices.Chunk(ids, historyStep) {
		var args []any
		for _, id := range some {
			args = append(args, id)
		}
		rows, err := s.query(ctx, "SELECT id FROM sandboxes WHERE id IN ("+marks(len(some))+") AND deleted_at < ?", append(args, s.timeArg(before))...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

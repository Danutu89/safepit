package store

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"
)

// HistoryStore can forget what nothing needs any more but the record itself.
type HistoryStore interface {
	// PruneHistory deletes the usage from before the given time, but for the
	// hours that may still change, and the rows of the sandboxes destroyed
	// before it. A row stays while a
	// sandbox forked from it has one. It works in small steps, so that others
	// get to the database in between, and returns what it deleted, also with
	// an error.
	PruneHistory(ctx context.Context, before time.Time) (Pruned, error)
}

// Pruned counts the rows PruneHistory deleted.
type Pruned struct{ Usage, Sandboxes, Hours int64 }

var (
	_ HistoryStore = (*SQL)(nil)
	_ HistoryStore = (*Memory)(nil)
)

// historyStep is how many rows one statement looks at.
const historyStep = 500

// PruneHistory implements HistoryStore. The pages it empties are used again by
// what is written later; the file of SQLite does not shrink.
func (s *SQL) PruneHistory(ctx context.Context, before time.Time) (Pruned, error) {
	var out Pruned
	var err error
	if out.Hours, err = s.pruneUsage(ctx, before, time.Now()); err != nil {
		return out, err
	}
	// Usage events are read from the oldest, by id: there is no index on the
	// time alone, and the rest of the table may be long.
	for done := false; !done; {
		start := time.Now()
		var last sql.NullInt64
		if err := s.queryRow(ctx, "SELECT MAX(id) FROM (SELECT id FROM usage_events ORDER BY id LIMIT ?) t", historyStep).Scan(&last); err != nil {
			return out, err
		}
		if !last.Valid {
			break
		}
		n, err := s.pruned(ctx, "DELETE FROM usage_events WHERE id <= ? AND at < ?", last.Int64, s.timeArg(before))
		out.Usage += n
		if err != nil {
			return out, err
		}
		// Events are written in order, give or take a clock.
		done = n == 0
		if err := yield(ctx, time.Since(start)); err != nil {
			return out, err
		}
	}
	// Sandboxes have random ids: the whole table, a range at a time.
	for from := ""; ; {
		start := time.Now()
		var last sql.NullString
		if err := s.queryRow(ctx, "SELECT MAX(id) FROM (SELECT id FROM sandboxes WHERE id > ? ORDER BY id LIMIT ?) t", from, historyStep).Scan(&last); err != nil {
			return out, err
		}
		if !last.Valid {
			return out, nil
		}
		n, err := s.pruned(ctx, `DELETE FROM sandboxes WHERE id > ? AND id <= ? AND deleted_at < ?
			AND NOT EXISTS (SELECT 1 FROM sandboxes c WHERE c.parent_id = sandboxes.id)`, from, last.String, s.timeArg(before))
		out.Sandboxes += n
		if err != nil {
			return out, err
		}
		from = last.String
		if err := yield(ctx, time.Since(start)); err != nil {
			return out, err
		}
	}
}

func (s *SQL) pruned(ctx context.Context, q string, args ...any) (int64, error) {
	res, err := s.execTurn(ctx, true, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// yield leaves the database to others for as long as the last step took.
func yield(ctx context.Context, took time.Duration) error {
	t := time.NewTimer(min(max(took, time.Millisecond), time.Second))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// PruneHistory implements HistoryStore.
func (m *Memory) PruneHistory(ctx context.Context, before time.Time) (Pruned, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := Pruned{Hours: m.pruneUsage(before, time.Now())}
	n := len(m.data.Usage)
	m.data.Usage = slices.DeleteFunc(m.data.Usage, func(e UsageEvent) bool { return e.At.Before(before) })
	out.Usage = int64(n - len(m.data.Usage))
	parents := map[string]bool{}
	for _, sb := range m.data.Sandboxes {
		parents[sb.ParentID] = true
	}
	n = len(m.data.Sandboxes)
	maps.DeleteFunc(m.data.Sandboxes, func(id string, sb Sandbox) bool {
		return sb.DeletedAt != nil && sb.DeletedAt.Before(before) && !parents[id]
	})
	out.Sandboxes = int64(n - len(m.data.Sandboxes))
	if out == (Pruned{}) {
		return out, nil
	}
	return out, m.persist()
}

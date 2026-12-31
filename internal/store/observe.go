package store

import (
	"context"
	"database/sql"
	"time"
)

// Timer hears how long each query and transaction took, with the wait for a
// connection and the tries again. kind is read, write or transaction.
type Timer func(kind string, took time.Duration)

// Observe has t hear of all that follows. Nothing may use the store yet.
func (s *SQL) Observe(t Timer) { s.timer = t }

func (s *SQL) timed(kind string) (done func()) {
	if s.timer == nil {
		return untimed
	}
	began := time.Now()
	return func() { s.timer(kind, time.Since(began)) }
}

func untimed() {}

// Pools returns the pools of connections by name: one for all, or for SQLite one
// for what writes and one for what only reads.
func (s *SQL) Pools() map[string]*sql.DB {
	if s.rdb == s.db {
		return map[string]*sql.DB{"all": s.db}
	}
	return map[string]*sql.DB{"write": s.db, "read": s.rdb}
}

// Totals is how much there is in the store, for all owners together.
type Totals struct {
	Sandboxes map[string]int // live ones, by state
	Queued    int            // creates that wait for their place
	// Deliveries that are pending, and when the first one of them is or was due;
	// the zero time without any.
	Deliveries int
	FirstDue   time.Time
}

// Totaler is a store that knows its Totals.
type Totaler interface {
	Totals(ctx context.Context) (Totals, error)
}

// Totals implements Totaler. The sandboxes and deliveries are counted in an index.
func (s *SQL) Totals(ctx context.Context) (Totals, error) {
	t := Totals{Sandboxes: map[string]int{}}
	rows, err := s.query(ctx, "SELECT state, COUNT(*) FROM sandboxes WHERE deleted_at IS NULL GROUP BY state")
	if err != nil {
		return t, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return t, err
		}
		t.Sandboxes[state] = n
	}
	if err := rows.Err(); err != nil {
		return t, err
	}
	// Before the next query: with one connection for all it would wait for it.
	rows.Close()
	if err := s.queryRow(ctx, "SELECT COUNT(*) FROM sandbox_queue WHERE placed = ?", s.boolArg(false)).Scan(&t.Queued); err != nil {
		return t, err
	}
	var due any
	if err := s.queryRow(ctx, "SELECT COUNT(*), MIN(next_attempt) FROM webhook_deliveries WHERE state = 'pending'").Scan(&t.Deliveries, &due); err != nil {
		return t, err
	}
	t.FirstDue = scanTime(due)
	return t, nil
}

// Totals implements Totaler.
func (m *Memory) Totals(context.Context) (Totals, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t := Totals{Sandboxes: map[string]int{}}
	for _, sb := range m.data.Sandboxes {
		if sb.DeletedAt == nil {
			t.Sandboxes[sb.State]++
		}
	}
	for _, w := range m.data.Queue {
		if !w.Placed {
			t.Queued++
		}
	}
	for _, d := range m.data.Deliveries {
		if d.State != DeliveryPending {
			continue
		}
		if t.Deliveries++; t.FirstDue.IsZero() || d.NextAttempt.Before(t.FirstDue) {
			t.FirstDue = d.NextAttempt.UTC()
		}
	}
	return t, nil
}

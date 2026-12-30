package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"time"
)

// OpenSQLiteWith is OpenSQLite through another database/sql driver, one that
// counts what the store does.
func OpenSQLiteWith(driver, path string) (*SQL, error) {
	return openSQLite(driver, path)
}

// PlanOf is how SQLite runs the reads that must not grow with the sandboxes of
// others.
func PlanOf(ctx context.Context, s *SQL, read string, page SandboxPage) (plan string, err error) {
	q, args := s.pageQuery(page)
	switch read {
	case "count":
		q, args = countByNodeQuery, nil
	case "node":
		q, args = nodeSandboxesQuery, []any{"n1"}
	}
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return "", err
		}
		plan += detail + "\n"
	}
	return plan, rows.Err()
}

// InWrite runs fn while a transaction that wrote is open.
func InWrite(ctx context.Context, s *SQL, fn func() error) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE sandboxes SET name = 'not yet'"); err != nil {
			return err
		}
		return fn()
	})
}

const WALLook = walLook

// SetWALMax makes s empty its WAL past size bytes.
func SetWALMax(s *SQL, size int64) { s.walMax = size }

// WritesSeen is how many writes boundWAL was told of.
func WritesSeen(s *SQL) int64 { return s.writes.Load() }

// LookAtWAL is what every WALLook-th write does.
func LookAtWAL(ctx context.Context, s *SQL) {
	s.writes.Store(walLook - 1)
	s.boundWAL(ctx, 1)
}

// WriterWaits is the busy_timeout of the connection that writes.
func WriterWaits(ctx context.Context, s *SQL) (ms int, err error) {
	err = s.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms)
	return ms, err
}

// AlwaysReading has a read open at every moment until ctx ends, and calls
// started with the first.
func AlwaysReading(ctx context.Context, s *SQL, started func()) error {
	var last *sql.Rows
	for {
		rows, err := s.query(context.Background(), "SELECT version FROM schema_migrations")
		if err != nil {
			return err
		}
		if !rows.Next() {
			return errors.New("nothing to read")
		}
		if last != nil {
			last.Close()
		}
		last = rows
		started()
		if ctx.Err() != nil {
			return last.Close()
		}
	}
}

// Readers are the connections for reads, or nil when s has none of their own.
func Readers(s *SQL) *sql.DB {
	if s.rdb == s.db {
		return nil
	}
	return s.rdb
}

const SharedMax = sharedMax

// ShareFor lets a transaction take in more writes for d instead of sharedTime,
// 0 for sharedTime again.
func ShareFor(s *SQL, d time.Duration) {
	s.writers.mu.Lock()
	defer s.writers.mu.Unlock()
	s.writers.time = cmp.Or(d, sharedTime)
}

// Waiting is how many writes stand in line, without those that are being done.
func Waiting(s *SQL) int {
	s.writers.mu.Lock()
	defer s.writers.mu.Unlock()
	return len(s.writers.queue)
}

// Working is whether a write is being done and nobody is in line.
func Working(s *SQL) bool {
	s.writers.mu.Lock()
	defer s.writers.mu.Unlock()
	return s.writers.running && len(s.writers.queue) == 0
}

// Write is withTx, and WriteLong a write that shares with nobody.
func Write(ctx context.Context, s *SQL, fn func(*sql.Tx) error) error { return s.withTx(ctx, fn) }

func WriteLong(ctx context.Context, s *SQL, q string) error {
	_, err := s.execTurn(ctx, true, q)
	return err
}

// WriterSynchronous is the synchronous setting of the connection that writes.
func WriterSynchronous(ctx context.Context, s *SQL) (n int, err error) {
	err = s.db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&n)
	return n, err
}

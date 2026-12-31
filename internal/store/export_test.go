package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// OpenSQLiteWith is OpenSQLite through another database/sql driver, one that
// counts what the store does.
func OpenSQLiteWith(driver, path string) (*SQL, error) {
	return openSQLite(context.Background(), driver, path, MigrateOptions{}, migrationsFor(false))
}

// OpenAsVersion opens a database as a program does whose newest migration is
// newest: an older version of Safepit.
func OpenAsVersion(ctx context.Context, dsn string, newest int, o MigrateOptions) (*SQL, error) {
	path, lite := strings.CutPrefix(dsn, "sqlite:")
	all := slices.DeleteFunc(migrationsFor(!lite), func(m migration) bool { return m.version > newest })
	return openWith(ctx, dsn, path, lite, o, all)
}

// OpenWithMigration opens a database as a program does that has one more
// migration.
func OpenWithMigration(ctx context.Context, dsn, query string, concurrently bool, o MigrateOptions) (*SQL, error) {
	path, lite := strings.CutPrefix(dsn, "sqlite:")
	all := migrationsFor(!lite)
	all = append(all, migration{version: all[len(all)-1].version + 1, sql: query, concurrently: concurrently})
	return openWith(ctx, dsn, path, lite, o, all)
}

func openWith(ctx context.Context, dsn, path string, lite bool, o MigrateOptions, all []migration) (*SQL, error) {
	if lite {
		return openSQLite(ctx, "sqlite", path, o, all)
	}
	return openPostgres(ctx, dsn, o, all)
}

// NewestMigration is the last one that this program knows.
func NewestMigration() int { all := migrationsFor(true); return all[len(all)-1].version }

// MigrationsAfter are those that a database at version v misses.
func MigrationsAfter(v int) (versions []int) {
	for _, m := range migrationsFor(true) {
		if m.version > v {
			versions = append(versions, m.version)
		}
	}
	return versions
}

// SameMigrations is whether both databases have the same migrations.
func SameMigrations() bool {
	return slices.EqualFunc(migrationsFor(true), migrationsFor(false), func(a, b migration) bool { return a.version == b.version })
}

// OnlyIndexes is whether what is marked to run CONCURRENTLY can.
func OnlyIndexes() error {
	for _, m := range migrationsFor(true) {
		for _, stmt := range splitStatements(m.sql) {
			if m.concurrently && !indexStatement.MatchString(stmt) {
				return fmt.Errorf("migration %d: %s", m.version, stmt)
			}
		}
	}
	return nil
}

// FreeDisk pretends that a disk has only so much room left.
func FreeDisk(bytes uint64) (undo func()) {
	old := freeDisk
	freeDisk = func(string) (uint64, error) { return bytes, nil }
	return func() { freeDisk = old }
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
	s.boundWAL(ctx)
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

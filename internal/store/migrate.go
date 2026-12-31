package store

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// MigrateOptions is how opening a database brings its schema up to date.
type MigrateOptions struct {
	// OnlyNew makes the schema of an empty database, and refuses another one
	// that is behind with a *SchemaError.
	OnlyNew bool
	// LockTimeout is how long a migration on Postgres waits for a table, and so
	// about how long it makes others wait, before it lets them through and tries
	// again (0 = DefaultLockTimeout).
	LockTimeout time.Duration
	// NoBackup migrates a SQLite database without a copy of it.
	NoBackup bool
	// Progress is told of each migration that is done or has to wait. Those of
	// an empty database are not worth a word.
	Progress func(MigrationProgress)
	// BackedUp is told where the copy of a SQLite database is.
	BackedUp func(path string)
}

// DefaultLockTimeout is MigrateOptions.LockTimeout.
const DefaultLockTimeout = 2 * time.Second

// Migration is one numbered change of the schema.
type Migration struct {
	Version int
	// Tables are those that it makes or changes.
	Tables []string
	// Concurrently is whether it only makes or drops indexes, which on Postgres
	// stops neither reads nor writes.
	Concurrently bool
}

// MigrationProgress is what became of one try of a migration.
type MigrationProgress struct {
	Migration
	Took time.Duration
	// Retry is why it will be tried again: somebody holds a lock. nil: done.
	Retry error
}

// Schema is how far the schema of a database is.
type Schema struct {
	// Current is the newest migration that the database has (0 = none), and
	// Newest the last one that this program knows.
	Current, Newest int
	// Empty is a database without anything of Safepit's in it.
	Empty bool
	// Missing are the migrations between the two.
	Missing []Migration
}

// SchemaError refuses a database that this program can't work with.
type SchemaError struct {
	Current, Newest int
	// Needs is the schema that a program has to know at least, if it is that
	// which is wrong.
	Needs int
}

func (e *SchemaError) Error() string {
	if e.Needs > 0 {
		return fmt.Sprintf("store: the database is only for versions of Safepit that know its schema %d, and this one knows %d: use a newer version", e.Needs, e.Newest)
	}
	return fmt.Sprintf("store: the schema of the database is %d, and this version of Safepit needs %d: run `sp migrate` on this database first, with the same version", e.Current, e.Newest)
}

const (
	// minSchemaKey is the setting that says which schema a program must know at
	// least. Migrations only add, so a program goes on working with a newer
	// database, until one takes away what it uses: that migration raises this.
	minSchemaKey = "min_schema"
	// settingsSince is the migration that made the settings.
	settingsSince = 5
)

const (
	// migrateTries is how often a migration waits for its lock. After each it
	// rests for as long as it waited: with 2 s that is 4 minutes.
	migrateTries = 60
	// An index that is made concurrently waits for the transactions that run,
	// and nobody waits for it. So it may take longer, or a report would make it
	// begin from the start again and again: 5 minutes, five times.
	concurrentTries = 5
	concurrentWaits = 150 // times the LockTimeout
	// turnPoll is how often a program looks whether another has migrated, and
	// turnWait how long.
	turnPoll = 100 * time.Millisecond
	turnWait = 10 * time.Minute
)

var tableName = regexp.MustCompile(`\b(?:TABLE|UPDATE|ON)\s+(?:IF NOT EXISTS\s+)?([a-z_]+)`)

func (m migration) about() Migration {
	out := Migration{Version: m.version, Concurrently: m.concurrently}
	for _, stmt := range splitStatements(m.sql) {
		if name := tableName.FindStringSubmatch(stmt); name != nil && !slices.Contains(out.Tables, name[1]) {
			out.Tables = append(out.Tables, name[1])
		}
	}
	return out
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

// look reads how far the schema is, and refuses a database that is not for
// this program any more. It writes nothing.
func (s *SQL) look(ctx context.Context, db rowQuerier) (Schema, error) {
	out := Schema{Newest: s.migrations[len(s.migrations)-1].version}
	// Only the schema that CREATE TABLE writes to counts: others in the
	// search_path of Postgres may have a store of their own.
	q := "SELECT COUNT(CASE name WHEN 'schema_migrations' THEN 1 END) > 0, COUNT(CASE name WHEN 'sandboxes' THEN 1 END) > 0 FROM sqlite_master WHERE type = 'table'"
	if s.pg {
		q = "SELECT to_regclass(quote_ident(current_schema()) || '.schema_migrations') IS NOT NULL, to_regclass(quote_ident(current_schema()) || '.sandboxes') IS NOT NULL"
	}
	var versions, sandboxes any
	if err := db.QueryRowContext(ctx, q).Scan(&versions, &sandboxes); err != nil {
		return out, err
	}
	if scanBool(versions) {
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&out.Current); err != nil {
			return out, err
		}
	}
	out.Empty = out.Current == 0 && !scanBool(sandboxes)
	if out.Current >= settingsSince {
		var min string
		err := db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = '"+minSchemaKey+"'").Scan(&min)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		if err == nil {
			needs, err := strconv.Atoi(min)
			if err != nil {
				return out, fmt.Errorf("store: the setting %s of the database is not a number", minSchemaKey)
			}
			if needs > out.Newest {
				return out, &SchemaError{Current: out.Current, Newest: out.Newest, Needs: needs}
			}
		}
	}
	for _, m := range s.migrations {
		if m.version > out.Current {
			out.Missing = append(out.Missing, m.about())
		}
	}
	return out, nil
}

// migrate brings the schema up to date. One that is needs no lock and no
// write: replicas that serve, and other processes on the same file, don't
// notice.
func (s *SQL) migrate(ctx context.Context, o MigrateOptions) error {
	o.LockTimeout = cmp.Or(o.LockTimeout, DefaultLockTimeout)
	for start := time.Now(); ; {
		now, err := s.look(ctx, s.db)
		for attempt := 0; !s.pg && isBusyErr(err) && attempt < maxBusyRetries; attempt++ {
			if err := busyBackoff(ctx, attempt); err != nil {
				return err
			}
			now, err = s.look(ctx, s.db)
		}
		if err != nil {
			return err
		}
		if len(now.Missing) == 0 {
			return nil
		}
		if o.OnlyNew && !now.Empty {
			return &SchemaError{Current: now.Current, Newest: now.Newest}
		}
		if !s.pg || now.Empty {
			err = s.migrateAtOnce(ctx, o)
		} else {
			err = s.migrateInUse(ctx, o)
		}
		if !errors.Is(err, errNotMyTurn) {
			return err
		}
		if time.Since(start) > turnWait {
			return fmt.Errorf("store: another process has been migrating this database for %v", turnWait)
		}
		if err := rest(ctx, turnPoll); err != nil {
			return err
		}
	}
}

// errNotMyTurn: look at the database again, somebody else is changing it.
var errNotMyTurn = errors.New("store: another process migrates")

func rest(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// migrateAtOnce runs everything that is missing in one transaction: on SQLite,
// and in an empty database, which nobody uses yet. So there is never half a
// schema that a replica would take for an old one.
func (s *SQL) migrateAtOnce(ctx context.Context, o MigrateOptions) error {
	var steps []MigrationProgress
	var backup string
	err := s.withTx(ctx, func(tx *sql.Tx) (err error) {
		steps, backup = nil, ""
		// Replicas starting together take turns: CREATE TABLE IF NOT EXISTS is
		// not safe against a concurrent one on Postgres.
		if err := s.txLock(ctx, tx, migrateLock); err != nil {
			return fmt.Errorf("store: migration lock: %w", err)
		}
		now, err := s.look(ctx, tx)
		if err != nil || len(now.Missing) == 0 {
			return err
		}
		if !now.Empty && (s.pg || o.OnlyNew) {
			return errNotMyTurn // an older version was faster
		}
		if !now.Empty && !o.NoBackup {
			// This transaction has the write lock and wrote nothing yet: the
			// copy is of the very state that the migrations begin with, and no
			// other process makes one at the same time.
			if backup, err = backupSQLite(ctx, s.file, now.Current); err != nil {
				return err
			}
			defer func() {
				if err != nil {
					os.Remove(backup) // nothing was changed
				}
			}()
		}
		appliedAt := "INTEGER NOT NULL"
		if s.pg {
			appliedAt = "TIMESTAMPTZ NOT NULL"
		}
		if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at "+appliedAt+")"); err != nil {
			return fmt.Errorf("store: schema_migrations: %w", err)
		}
		for _, m := range s.migrations {
			if m.version <= now.Current {
				continue
			}
			start := time.Now()
			for _, stmt := range splitStatements(m.sql) {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("store: migration %d: %w", m.version, err)
				}
			}
			if err := s.migrated(ctx, tx, m.version); err != nil {
				return err
			}
			if !now.Empty {
				steps = append(steps, MigrationProgress{Migration: m.about(), Took: time.Since(start)})
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if backup != "" && o.BackedUp != nil {
		o.BackedUp(backup)
	}
	for _, step := range steps {
		if o.Progress != nil {
			o.Progress(step)
		}
	}
	return nil
}

func (s *SQL) migrated(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, version int) error {
	_, err := db.ExecContext(ctx, s.rebind("INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?) ON CONFLICT (version) DO NOTHING"), version, s.timeArg(time.Now().UTC()))
	return err
}

const (
	// migrateLock is held by each transaction that migrates, also by those of
	// the versions that ran all of them in one.
	migrateLock = "migrate"
	// turnLock is held by the program that migrates a Postgres database in use,
	// from the first migration to the last. Whoever waited inside the database
	// for it would have a snapshot, and an index made CONCURRENTLY waits for
	// those: each would wait for the other. So it is only ever tried. It isn't
	// migrateLock, for which older versions do wait.
	turnLock = "migrations"
)

// migrateInUse migrates a Postgres database while replicas serve: each
// migration by itself, and none waits for a lock longer than others can bear.
func (s *SQL) migrateInUse(ctx context.Context, o MigrateOptions) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	// The lock and the settings belong to this connection, and end with it.
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })
	var mine bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock("+pgLockKey+")", turnLock).Scan(&mine); err != nil {
		return fmt.Errorf("store: migration lock: %w", err)
	}
	if !mine {
		return errNotMyTurn
	}
	// A limit that the role or the database has for queries is not meant for
	// an index of a long table.
	if _, err := conn.ExecContext(ctx, "SET statement_timeout = 0"); err != nil {
		return err
	}
	now, err := s.look(ctx, conn)
	if err != nil {
		return err
	}
	for _, m := range s.migrations {
		if m.version <= now.Current {
			continue
		}
		run, tries := s.migrateTx, migrateTries
		if m.concurrently {
			run, tries = s.migrateIndexes, concurrentTries
		}
		for try := 1; ; try++ {
			start := time.Now()
			err := run(ctx, conn, m, o.LockTimeout)
			again := isLockErr(err) && try < tries
			if err != nil && !again {
				if isLockErr(err) {
					return fmt.Errorf("store: migration %d of %s: gave up after %d tries, because another transaction holds a lock (pg_stat_activity shows the long ones); what is done stays, so run it again: %w", m.version, strings.Join(m.about().Tables, ", "), try, err)
				}
				return fmt.Errorf("store: migration %d: %w", m.version, err)
			}
			if o.Progress != nil {
				o.Progress(MigrationProgress{Migration: m.about(), Took: time.Since(start), Retry: err})
			}
			if err == nil {
				break
			}
			// Everybody who waited behind this migration gets their turn.
			if err := rest(ctx, o.LockTimeout); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrateTx runs one migration in a transaction of its own. What waits behind
// it waits for all its statements, so they share one timeout.
func (s *SQL) migrateTx(ctx context.Context, conn *sql.Conn, m migration, wait time.Duration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	deadline := time.Now().Add(wait)
	limit := func() error {
		// Never 0, which is no limit. A statement that finds its table free
		// needs no time at all.
		left := max(time.Until(deadline), min(wait, 100*time.Millisecond))
		_, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", max(left.Milliseconds(), 1)))
		return err
	}
	if err := limit(); err != nil {
		return err
	}
	if err := s.txLock(ctx, tx, migrateLock); err != nil {
		return err
	}
	var done bool // by an older version, which doesn't know turnLock
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version >= $1)", m.version).Scan(&done); err != nil || done {
		return err
	}
	for _, stmt := range splitStatements(m.sql) {
		if err := limit(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := s.migrated(ctx, tx, m.version); err != nil {
		return err
	}
	return tx.Commit()
}

var indexStatement = regexp.MustCompile(`^(CREATE INDEX) (IF NOT EXISTS) ([a-z_]+) ON |^(DROP INDEX) (IF EXISTS) ([a-z_]+)$`)

// migrateIndexes runs a migration of indexes without a transaction, which
// CONCURRENTLY doesn't allow. One that was interrupted is run again from its
// first statement.
func (s *SQL) migrateIndexes(ctx context.Context, conn *sql.Conn, m migration, wait time.Duration) error {
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET lock_timeout = %d", max((wait*concurrentWaits).Milliseconds(), 1))); err != nil {
		return err
	}
	for _, stmt := range splitStatements(m.sql) {
		p := indexStatement.FindStringSubmatch(stmt)
		if p == nil {
			return fmt.Errorf("%q can't run concurrently", stmt)
		}
		if name := p[3]; name != "" {
			// What an interrupted CREATE leaves has the name of the index, costs
			// every write, and serves no read.
			var broken bool
			err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
				WHERE c.relname = $1 AND c.relnamespace = current_schema()::regnamespace AND NOT i.indisvalid)`, name).Scan(&broken)
			if err != nil {
				return err
			}
			if broken {
				if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+name); err != nil {
					return err
				}
			}
		}
		verb := p[1] + p[4]
		if _, err := conn.ExecContext(ctx, verb+" CONCURRENTLY"+strings.TrimPrefix(stmt, verb)); err != nil {
			return err
		}
	}
	return s.migrated(ctx, conn, m.version)
}

// isLockErr: somebody else holds a lock, now. A deadlock is broken by ending
// one of the two, and that may be this one.
func isLockErr(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "55P03" || pg.Code == "40P01") // lock_not_available, deadlock_detected
}

// CheckSchema says how far the schema of a SQL database is, without changing
// anything. A SQLite file that isn't there is an empty database.
func CheckSchema(ctx context.Context, dsn string) (Schema, error) {
	s := &SQL{}
	var err error
	if path, ok := strings.CutPrefix(dsn, "sqlite:"); ok {
		s.migrations = migrationsFor(false)
		if fi, serr := os.Stat(path); path == "" || errors.Is(serr, os.ErrNotExist) || serr == nil && fi.Size() == 0 {
			none, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				return Schema{}, err
			}
			defer none.Close()
			return s.look(ctx, none)
		}
		s.db, err = sql.Open("sqlite", readOnlySQLiteDSN(path))
	} else if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		s.pg, s.migrations = true, migrationsFor(true)
		s.db, err = openPgx(dsn)
	} else {
		return Schema{}, fmt.Errorf("store: a %s store has no schema", DSNKind(dsn))
	}
	if err != nil {
		return Schema{}, err
	}
	defer s.db.Close()
	return s.look(ctx, s.db)
}

// readOnlySQLiteDSN reads a database as it is: no pragma changes the file.
func readOnlySQLiteDSN(path string) string {
	return "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=query_only(1)"
}

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/Danutu89/safepit/internal/proto"
)

// Open opens a store from a DSN:
//
//	memory                        in-memory, not persisted
//	file:<path>                   JSON-persisted memory store (state.json)
//	sqlite:<path>                 SQLite (WAL, embedded migrations)
//	postgres://… / postgresql://… Postgres
func Open(dsn string) (Store, error) {
	return OpenWith(context.Background(), dsn, MigrateOptions{})
}

// OpenWith is Open that migrates a SQL database as o says. ctx is for the
// opening alone.
func OpenWith(ctx context.Context, dsn string, o MigrateOptions) (Store, error) {
	switch {
	case dsn == "memory":
		return NewMemory(), nil
	case strings.HasPrefix(dsn, "file:"):
		return OpenFile(strings.TrimPrefix(dsn, "file:"))
	case strings.HasPrefix(dsn, "sqlite:"):
		return sqlStore(openSQLiteFile(ctx, strings.TrimPrefix(dsn, "sqlite:"), o))
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		return sqlStore(openPostgres(ctx, dsn, o, migrationsFor(true)))
	default:
		return nil, fmt.Errorf("store: unknown dsn %q (want memory, file:, sqlite: or postgres://)", DSNKind(dsn))
	}
}

// sqlStore keeps a nil *SQL from becoming a Store that isn't nil.
func sqlStore(s *SQL, err error) (Store, error) {
	if err != nil {
		return nil, err
	}
	return s, nil
}

// NewSQLiteDSN returns the DSN for a SQLite file with WAL, busy_timeout and
// foreign keys enabled (for callers that need to inspect the file first).
func NewSQLiteDSN(path string) string {
	if path == ":memory:" {
		return path
	}
	// _txlock=immediate makes every BeginTx start with BEGIN IMMEDIATE: a write
	// transaction takes the write lock up front instead of failing later with
	// SQLITE_BUSY when upgrading a read lock (multiple processes, one file).
	return "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"
}

// SQL is a Store over database/sql (SQLite or Postgres). One dialect layer
// keeps the queries shared: placeholders are written with "?", converted to
// $n on Postgres, and metadata is bound as JSON text / JSONB respectively.
type SQL struct {
	gate ownerGate

	db *sql.DB
	// rdb is where a read outside a transaction goes: db, or for SQLite in WAL
	// mode connections of their own, which don't wait for the one that writes.
	// They refuse every write (query_only).
	rdb *sql.DB
	pg  bool
	wal bool // SQLite, and its journal is a WAL

	file       string      // of SQLite
	migrations []migration // migrationsFor, or others in a test

	walMax int64        // walLimit, or less in a test
	writes atomic.Int64 // counted for boundWAL
	timer  Timer        // see Observe
	hot    hotReads     // see prepared.go
}

type dialect struct {
	pg bool
}

// rebind converts "?" placeholders to $1, $2, … on Postgres.
func (s *SQL) rebind(q string) string {
	if !s.pg {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *SQL) metaExpr() string {
	if s.pg {
		return "CAST(? AS jsonb)"
	}
	return "?"
}

func (s *SQL) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	defer s.timed("write")()
	var (
		res sql.Result
		err error
	)
	for attempt := 0; ; attempt++ {
		res, err = s.db.ExecContext(ctx, s.rebind(q), args...)
		if s.pg || !isBusyErr(err) || attempt >= maxBusyRetries {
			if err == nil {
				s.boundWAL(ctx)
			}
			return res, err
		}
		if werr := busyBackoff(ctx, attempt); werr != nil {
			return nil, werr
		}
	}
}

// maxBusyRetries bounds how many times a SQLite write is retried when another
// process holds the write lock (busy_timeout usually absorbs it first).
const maxBusyRetries = 6

func isBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// busyBackoff sleeps a small, growing delay between retries of a busy SQLite
// write. It returns ctx.Err() if the context is cancelled first.
func busyBackoff(ctx context.Context, attempt int) error {
	d := time.Duration(10<<attempt) * time.Millisecond
	if d > 200*time.Millisecond {
		d = 200 * time.Millisecond
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// withTx runs fn in a write transaction; on SQLite the transaction starts
// with BEGIN IMMEDIATE (see NewSQLiteDSN). On SQLITE_BUSY/LOCKED the whole
// transaction is retried a bounded number of times with a small backoff.
func (s *SQL) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	defer s.timed("transaction")()
	var err error
	for attempt := 0; ; attempt++ {
		var tx *sql.Tx
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			if !s.pg && isBusyErr(err) && attempt < maxBusyRetries {
				if werr := busyBackoff(ctx, attempt); werr != nil {
					return werr
				}
				continue
			}
			return err
		}
		err = fn(tx)
		if err != nil {
			tx.Rollback()
			if !s.pg && isBusyErr(err) && attempt < maxBusyRetries {
				if werr := busyBackoff(ctx, attempt); werr != nil {
					return werr
				}
				continue
			}
			return err
		}
		err = tx.Commit()
		if err == nil {
			s.boundWAL(ctx)
			return nil
		}
		if !s.pg && isBusyErr(err) && attempt < maxBusyRetries {
			if werr := busyBackoff(ctx, attempt); werr != nil {
				return werr
			}
			continue
		}
		return err
	}
}

const (
	walLook = 1000 // writes between two looks at the WAL
	// walLimit is the size past which the WAL is emptied, in bytes.
	walLimit = 64 << 20
	// walWait is how long that may hold the writes back, for each walLimit that
	// the WAL has: reads that are always longer than the first waits don't let
	// it grow for ever.
	walWait     = 100 * time.Millisecond
	busyTimeout = 5 * time.Second // as in NewSQLiteDSN
)

// boundWAL is called after a write. SQLite copies the WAL into the database by
// itself, but starts it again only at a moment when nobody reads from it, and
// with several readers that moment may never come. Past the limit this waits a
// little for the reads that run, and empties the WAL. What fails here is tried
// again after the next walLook writes: the write itself is done.
func (s *SQL) boundWAL(ctx context.Context) {
	if !s.wal || s.writes.Add(1)%walLook != 0 {
		return
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	var busy, frames, copied int64
	err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied)
	size := frames * 4096 // the size of a page
	if err != nil || size < s.walMax {
		return
	}
	setWait := func(ctx context.Context, d time.Duration) error {
		_, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", d.Milliseconds()))
		return err
	}
	if setWait(ctx, min(walWait*time.Duration(size/s.walMax), busyTimeout)) == nil {
		conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied)
	}
	if setWait(context.WithoutCancel(ctx), busyTimeout) != nil {
		// The next write opens another connection, with the timeout of the DSN.
		conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// queryRow and query only read, and see every write that returned before them.
// A statement that writes and returns rows goes to writeRow, and a read that
// decides about a write belongs in its transaction.
func (s *SQL) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	defer s.timed("read")()
	return s.rdb.QueryRowContext(ctx, s.rebind(q), args...)
}

func (s *SQL) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	defer s.timed("read")()
	return s.rdb.QueryContext(ctx, s.rebind(q), args...)
}

// writeRow is queryRow for a statement that writes.
func (s *SQL) writeRow(ctx context.Context, q string, args ...any) *sql.Row {
	defer s.timed("write")()
	return s.db.QueryRowContext(ctx, s.rebind(q), args...)
}

// timeArg converts a time to the column representation of the dialect:
// unix nanoseconds (INTEGER) on SQLite, TIMESTAMPTZ on Postgres.
func (s *SQL) timeArg(t time.Time) any {
	if s.pg {
		return t.UTC()
	}
	return t.UTC().UnixNano()
}

func (s *SQL) timePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return s.timeArg(*t)
}

// timeArgOrNil converts a time to a nullable column argument (zero = NULL).
func (s *SQL) timeArgOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return s.timeArg(t)
}

// boolArg converts a bool for the dialect (INTEGER 0/1 on SQLite).
func (s *SQL) boolArg(b bool) any {
	if s.pg {
		return b
	}
	if b {
		return int64(1)
	}
	return int64(0)
}

// scanTime accepts the driver representations from both dialects.
func scanTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t.UTC()
	case int64:
		return time.Unix(0, t).UTC()
	case []byte:
		if t == nil {
			return time.Time{}
		}
		var out time.Time
		if err := out.UnmarshalText(t); err == nil {
			return out.UTC()
		}
	case string:
		var out time.Time
		if err := out.UnmarshalText([]byte(t)); err == nil {
			return out.UTC()
		}
	case nil:
		return time.Time{}
	}
	return time.Time{}
}

func scanTimePtr(v any) *time.Time {
	if v == nil {
		return nil
	}
	t := scanTime(v)
	return &t
}

func scanBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case int64:
		return b != 0
	case []byte:
		return len(b) > 0 && (b[0] == '1' || b[0] == 't')
	case string:
		return b == "1" || b == "t" || b == "true"
	}
	return false
}

func decodeMeta(v any) (map[string]string, error) {
	var raw []byte
	switch m := v.(type) {
	case nil:
		return nil, nil
	case []byte:
		raw = m
	case string:
		raw = []byte(m)
	default:
		return nil, fmt.Errorf("store: unexpected metadata type %T", v)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func encodeMeta(m map[string]string) (string, error) {
	if m == nil {
		return "null", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// isUniqueErr reports whether err is a write refused because the row already
// exists. The other constraints (foreign key, check, not null, trigger) are
// not duplicates.
func isUniqueErr(err error) bool {
	var lite *sqlite.Error
	if errors.As(err, &lite) {
		return lite.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE || lite.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" // unique_violation
}

// sqliteReaders is how many reads run at the same time: the short ones of the
// requests still have a connection while a few long lists or exports run. Each
// has a page cache of its own, of up to 2 MB.
const sqliteReaders = 4

// OpenSQLite opens (creating if needed) a SQLite-backed store. WAL,
// busy_timeout and foreign keys are enabled; a single connection for all that
// writes avoids SQLITE_BUSY between writers.
func OpenSQLite(path string) (*SQL, error) {
	return openSQLiteFile(context.Background(), path, MigrateOptions{})
}

func openSQLiteFile(ctx context.Context, path string, o MigrateOptions) (*SQL, error) {
	if path == "" {
		return nil, errors.New("store: sqlite path is required")
	}
	if err := os.MkdirAll(dirOf(path), 0o755); err != nil {
		return nil, err
	}
	if err := makeSQLitePrivate(path); err != nil {
		return nil, err
	}
	return openSQLite(ctx, "sqlite", path, o, migrationsFor(false))
}

func openSQLite(ctx context.Context, driver, path string, o MigrateOptions, all []migration) (*SQL, error) {
	db, err := sql.Open(driver, NewSQLiteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &SQL{db: db, rdb: db, walMax: walLimit, file: path, migrations: all}
	if err := s.init(ctx, o); err != nil {
		db.Close()
		return nil, err
	}
	// Without WAL (:memory:, or a file system that can't share memory between
	// connections) a reader and the writer would lock each other out.
	if !s.wal {
		return s, nil
	}
	if s.rdb, err = sql.Open(driver, NewSQLiteDSN(path)+"&_pragma=query_only(1)"); err != nil {
		db.Close()
		return nil, err
	}
	s.rdb.SetMaxOpenConns(sqliteReaders)
	s.rdb.SetMaxIdleConns(sqliteReaders)
	return s, nil
}

// makeSQLitePrivate leaves the database readable by its owner only: it creates
// a missing file with mode 0600 (SQLite gives -wal and -shm the mode of the
// database) and tightens the files an older version left open to others. An
// existing file is never opened here: closing it would drop the POSIX locks
// another connection of this process holds on it.
func makeSQLitePrivate(path string) error {
	if path == ":memory:" {
		return nil
	}
	if fi, err := os.Stat(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err == nil && fi.IsDir() {
		return fmt.Errorf("store: %s is a directory, not a database file", path)
	}
	// SQLite follows a symlink, even to a file that doesn't exist yet, and
	// names -wal and -shm after the target.
	if target, err := os.Readlink(path); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return makeSQLitePrivate(target)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		return f.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err == nil && fi.Mode().Perm()&0o077 != 0 {
			err = os.Chmod(p, 0o600)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: make the database private: %w", err)
		}
	}
	return nil
}

func dirOf(path string) string {
	i := strings.LastIndex(path, "/")
	if i <= 0 {
		return "."
	}
	return path[:i]
}

// pgMaxConns bounds the connections of one gateway, unless SetMaxConns says
// something else. Postgres accepts 100 by default, for all replicas together:
// past that it refuses connections, while a query waiting for a free one only
// takes longer.
const pgMaxConns = 20

// What --db-max-conns may be. With fewer than MinMaxConns the creates of a few
// owners (ownerConns each) would leave none for anything else.
const (
	DefaultMaxConns = pgMaxConns
	MinMaxConns     = 5
	MaxMaxConns     = 1000
)

// SetMaxConns has s open at most n connections to Postgres. It changes nothing
// for SQLite.
func (s *SQL) SetMaxConns(n int) {
	if s.pg {
		s.db.SetMaxOpenConns(n)
		s.db.SetMaxIdleConns(n)
	}
}

// OpenPostgres opens a Postgres-backed store.
func OpenPostgres(dsn string) (*SQL, error) {
	return openPostgres(context.Background(), dsn, MigrateOptions{}, migrationsFor(true))
}

func openPostgres(ctx context.Context, dsn string, o MigrateOptions, all []migration) (*SQL, error) {
	db, err := openPgx(dsn)
	if err != nil {
		return nil, err
	}
	s := &SQL{db: db, rdb: db, pg: true, migrations: all}
	if err := s.init(ctx, o); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func openPgx(dsn string) (*sql.DB, error) {
	// The driver's own parse errors quote the DSN and may show its password.
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		if _, err := url.Parse(dsn); err != nil {
			return nil, errors.New("store: the postgres DSN is not a valid URL (percent-encode special characters in the user and the password)")
		}
		return nil, errors.New("store: the postgres DSN has a wrong port, sslmode or other option")
	}
	cfg.DialFunc = dialPostgres
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(pgMaxConns)
	db.SetMaxIdleConns(pgMaxConns)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}

func (s *SQL) init(ctx context.Context, o MigrateOptions) error {
	// The first ping opens the connection, which runs the DSN's pragmas.
	err := s.db.PingContext(ctx)
	for attempt := 0; !s.pg && isBusyErr(err) && attempt < maxBusyRetries; attempt++ {
		if werr := busyBackoff(ctx, attempt); werr != nil {
			return werr
		}
		err = s.db.PingContext(ctx)
	}
	if err != nil {
		return err
	}
	if !s.pg {
		// Opening the same file from several processes at once can hit a
		// transient busy on journal_mode; the DSN already sets the pragmas per
		// connection, so retry briefly before giving up.
		for _, p := range []string{"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON"} {
			var err error
			for attempt := 0; attempt <= maxBusyRetries; attempt++ {
				var now string // what the pragma is after it, if it says
				if err = s.db.QueryRowContext(ctx, p).Scan(&now); errors.Is(err, sql.ErrNoRows) {
					err = nil
				}
				s.wal = s.wal || now == "wal"
				if !isBusyErr(err) {
					break
				}
				if werr := busyBackoff(ctx, attempt); werr != nil {
					return werr
				}
			}
			if err != nil {
				return fmt.Errorf("store: sqlite pragma %s: %w", p, err)
			}
		}
	}
	return s.migrate(ctx, o)
}

type migration struct {
	version int
	sql     string
	// concurrently is for one that only makes and drops indexes of tables that
	// may be long, with IF NOT EXISTS and IF EXISTS. On a Postgres database that
	// is in use each of its statements runs CONCURRENTLY, and none in a
	// transaction.
	concurrently bool
	then         []string // statements that have a ; of their own
}

func (m migration) statements() []string { return append(splitStatements(m.sql), m.then...) }

// sqliteSchema is migration 1 for SQLite: the equivalent of schema.sql with
// SQLite types (timestamps as unix nanoseconds, JSON metadata as TEXT).
const sqliteSchema = `
CREATE TABLE IF NOT EXISTS api_keys (
    id          TEXT PRIMARY KEY,
    owner_id    TEXT NOT NULL,
    name        TEXT NOT NULL DEFAULT '',
    hash        TEXT NOT NULL UNIQUE,
    prefix      TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    revoked_at  INTEGER
);
CREATE INDEX IF NOT EXISTS api_keys_owner ON api_keys (owner_id);

CREATE TABLE IF NOT EXISTS nodes (
    id              TEXT PRIMARY KEY,
    url             TEXT NOT NULL DEFAULT '',
    runtime         TEXT NOT NULL,
    capacity        INTEGER NOT NULL DEFAULT 0,
    token_hash      TEXT NOT NULL,
    state           TEXT NOT NULL DEFAULT 'ready',
    sandboxes       INTEGER NOT NULL DEFAULT 0,
    version         TEXT NOT NULL DEFAULT '',
    cpu_template    TEXT NOT NULL DEFAULT '',
    last_heartbeat  INTEGER NOT NULL,
    created_at      INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS templates (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL UNIQUE,
    rootfs_key    TEXT NOT NULL,
    kernel_key    TEXT NOT NULL,
    snapshot_key  TEXT,
    vcpus         INTEGER NOT NULL DEFAULT 1,
    memory_mib    INTEGER NOT NULL DEFAULT 512,
    created_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sandboxes (
    id            TEXT PRIMARY KEY,
    owner_id      TEXT NOT NULL,
    template_id   TEXT NOT NULL,
    node_id       TEXT,
    runtime       TEXT NOT NULL,
    state         TEXT NOT NULL,
    snapshot_key  TEXT,
    parent_id     TEXT,
    metadata      TEXT NOT NULL DEFAULT '{}',
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    deleted_at    INTEGER
);
CREATE INDEX IF NOT EXISTS sandboxes_owner ON sandboxes (owner_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS sandboxes_node  ON sandboxes (node_id)  WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS usage_events (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    sandbox_id  TEXT NOT NULL,
    owner_id    TEXT NOT NULL,
    kind        TEXT NOT NULL,
    quantity    INTEGER NOT NULL DEFAULT 1,
    at          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_events_owner_at ON usage_events (owner_id, at);
CREATE INDEX IF NOT EXISTS usage_events_sandbox ON usage_events (sandbox_id);
`

// sqliteCoordinationSchema is migration 4 for SQLite: gateway replicas,
// leases and the shared rate-limit windows (HA).
const sqliteCoordinationSchema = `
CREATE TABLE IF NOT EXISTS replicas (
    id             TEXT PRIMARY KEY,
    internal_addr  TEXT NOT NULL DEFAULT '',
    started_at     INTEGER NOT NULL,
    heartbeat_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS leases (
    name       TEXT PRIMARY KEY,
    holder     TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS rate_windows (
    key        TEXT NOT NULL,
    window_sec INTEGER NOT NULL,
    count      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (key, window_sec)
);
CREATE TABLE IF NOT EXISTS node_routes (
    node_id    TEXT NOT NULL,
    replica_id TEXT NOT NULL,
    conns      INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (node_id, replica_id)
);
`

// pgCoordinationSchema is migration 4 for Postgres.
const pgCoordinationSchema = `
CREATE TABLE IF NOT EXISTS replicas (
    id             TEXT PRIMARY KEY,
    internal_addr  TEXT NOT NULL DEFAULT '',
    started_at     TIMESTAMPTZ NOT NULL,
    heartbeat_at   TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS leases (
    name       TEXT PRIMARY KEY,
    holder     TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS rate_windows (
    key        TEXT NOT NULL,
    window_sec BIGINT NOT NULL,
    count      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (key, window_sec)
);
CREATE TABLE IF NOT EXISTS node_routes (
    node_id    TEXT NOT NULL,
    replica_id TEXT NOT NULL,
    conns      INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (node_id, replica_id)
);
`

// sqliteJoinTokensSchema is migration 6 for SQLite: expiring join tokens.
const sqliteJoinTokensSchema = `
CREATE TABLE IF NOT EXISTS join_tokens (
    id          TEXT PRIMARY KEY,
    token_hash  TEXT NOT NULL UNIQUE,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER,
    max_uses    INTEGER NOT NULL DEFAULT 0,
    uses        INTEGER NOT NULL DEFAULT 0,
    revoked_at  INTEGER
);
`

// pgJoinTokensSchema is migration 6 for Postgres.
const pgJoinTokensSchema = `
CREATE TABLE IF NOT EXISTS join_tokens (
    id          TEXT PRIMARY KEY,
    token_hash  TEXT NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ,
    max_uses    INTEGER NOT NULL DEFAULT 0,
    uses        INTEGER NOT NULL DEFAULT 0,
    revoked_at  TIMESTAMPTZ
);
`

// sqliteNodeTokenSchema is migration 7 for SQLite: node token rotation and
// revocation columns.
const sqliteNodeTokenSchema = `
ALTER TABLE nodes ADD COLUMN pending_token_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN pending_token_enc TEXT;
ALTER TABLE nodes ADD COLUMN pending_token_issued_at INTEGER;
ALTER TABLE nodes ADD COLUMN token_issued_at INTEGER;
ALTER TABLE nodes ADD COLUMN token_rotate INTEGER NOT NULL DEFAULT 0;
`

// pgNodeTokenSchema is migration 7 for Postgres.
const pgNodeTokenSchema = `
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS pending_token_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS pending_token_enc TEXT;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS pending_token_issued_at TIMESTAMPTZ;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS token_issued_at TIMESTAMPTZ;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS token_rotate BOOLEAN NOT NULL DEFAULT false;
`

// alignTemplateSQL is migration 8: the built-in template row said 2 vCPU and
// 1024 MiB, while its sandboxes got 1 and 512. A row somebody changed stays;
// alignBuiltInTemplate is the same for state files.
const alignTemplateSQL = `UPDATE templates SET vcpus = 1, memory_mib = 512
	WHERE id = 'base' AND name = 'base' AND vcpus = 2 AND memory_mib = 1024
	AND rootfs_key = '' AND kernel_key = '' AND snapshot_key IS NULL`

// pgTemplateDefaults is the rest of migration 8 on Postgres. SQLite cannot
// change a column default, and every insert names both columns.
const pgTemplateDefaults = "ALTER TABLE templates ALTER COLUMN vcpus SET DEFAULT 1; ALTER TABLE templates ALTER COLUMN memory_mib SET DEFAULT 512; "

// Migration 9: limits per API key, and what each sandbox runs under. The
// policies are JSON text the store does not look into.
const (
	sqlitePolicySchema = `
ALTER TABLE api_keys ADD COLUMN policy TEXT NOT NULL DEFAULT '';
ALTER TABLE api_keys ADD COLUMN sandbox_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN api_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN egress_policy TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN idle_pause_sec INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ADD COLUMN idle_delete_sec INTEGER NOT NULL DEFAULT 0;
` + policyIndex
	pgPolicySchema = `
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS policy TEXT NOT NULL DEFAULT '';
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS sandbox_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS api_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS egress_policy TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS idle_pause_sec INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS idle_delete_sec INTEGER NOT NULL DEFAULT 0;
` + policyIndex
	policyIndex = "CREATE INDEX IF NOT EXISTS sandboxes_api_key ON sandboxes (api_key_id) WHERE deleted_at IS NULL"
)

// Migration 10: keys bound to one sandbox, made with another key.
const boundKeyIndex = "CREATE INDEX IF NOT EXISTS api_keys_sandbox ON api_keys (sandbox_id) WHERE sandbox_id <> ''"

// Migration 15: the sandboxes of each node are counted from the index alone
// (SQLite reads the row for a column that is only in the WHERE of the index),
// and those of an owner are in order in theirs.
const listIndexes = `
CREATE INDEX IF NOT EXISTS sandboxes_owner_created ON sandboxes (owner_id, created_at, id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS sandboxes_node_state ON sandboxes (node_id, state, deleted_at) WHERE deleted_at IS NULL;
DROP INDEX IF EXISTS sandboxes_owner;
DROP INDEX IF EXISTS sandboxes_node`

// Migration 16: PruneHistory asks whether a destroyed sandbox has forks, and so
// does the foreign key on Postgres.
const parentIndex = "CREATE INDEX IF NOT EXISTS sandboxes_parent ON sandboxes (parent_id) WHERE parent_id IS NOT NULL"

// Migration 33: what an owner has is counted at each of their creates and at
// each /me, from the index alone. The second column is one that no query asks
// for, or SQLite, which has no statistics, would take this index for the
// sandboxes of a key and sort them.
const ownerUseIndex = "CREATE INDEX IF NOT EXISTS sandboxes_owner_use ON sandboxes (owner_id, stored_bytes, state, api_key_id, deleted_at) WHERE deleted_at IS NULL"

// nodeLoadIndex is migration 43: what is on each node is summed up from the index
// alone, at each create. It takes the place of the one of migration 15.
const nodeLoadIndex = `
CREATE INDEX IF NOT EXISTS sandboxes_node_load ON sandboxes (node_id, state, deleted_at, vcpus, memory_mib, owner_id) WHERE deleted_at IS NULL;
DROP INDEX IF EXISTS sandboxes_node_state`

func migrationsFor(pg bool) []migration {
	if pg {
		return []migration{
			{version: 1, sql: PostgresSchema},
			{version: 2, sql: "ALTER TABLE nodes ADD COLUMN IF NOT EXISTS snapshots_shared BOOLEAN NOT NULL DEFAULT false"},
			{version: 3, sql: "ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ; ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS preview_auth TEXT NOT NULL DEFAULT 'public'"},
			{version: 4, sql: pgCoordinationSchema},
			{version: 5, sql: "ALTER TABLE nodes ADD COLUMN IF NOT EXISTS token_enc TEXT; CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)"},
			{version: 6, sql: pgJoinTokensSchema},
			{version: 7, sql: pgNodeTokenSchema},
			{version: 8, sql: pgTemplateDefaults + alignTemplateSQL},
			{version: 9, sql: pgPolicySchema},
			{version: 10, sql: "ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS parent_id TEXT NOT NULL DEFAULT ''; " + boundKeyIndex},
			{version: 11, sql: secretsSchema(pg)},
			{version: 12, sql: "ALTER TABLE secrets ADD COLUMN IF NOT EXISTS config TEXT NOT NULL DEFAULT ''"},
			{version: 13, sql: "ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS state_reason TEXT NOT NULL DEFAULT ''"},
			{version: 14, sql: "ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS agent_auth TEXT NOT NULL DEFAULT ''; " + authProfilesSchema(pg)},
			{version: 15, sql: listIndexes, concurrently: true},
			{version: 16, sql: parentIndex, concurrently: true},
			{version: 17, sql: "ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS desktop_link_gen BIGINT NOT NULL DEFAULT 0"},
			{version: 18, sql: webhooksSchema(pg)},
			{version: 19, sql: callsSchema(pg)},
			{version: 20, sql: snapshotsSchema(pg)},
			{version: 21, sql: accessRequestsSchema(pg)},
			{version: 22, sql: adminSchema(pg)},
			{version: 23, sql: ownersSchema(pg)},
			{version: 24, sql: usageSchema(pg)},
			{version: 25, sql: eventsSchema(pg)},
			{version: 26, sql: "ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS name TEXT NOT NULL DEFAULT ''"},
			{version: 27, sql: keyUseSchema(pg)},
			{version: 28, sql: secretUsesSchema(pg)},
			{version: 29, sql: agentDefaultsSchema},
			{version: 30, sql: runsSchema(pg)},
			{version: 31, sql: defaultSizeSchema(pg)},
			{version: 32, sql: queueSchema(pg)},
			{version: 33, sql: ownerUseIndex, concurrently: true},
			{version: 34, sql: guardsSchema(pg)},
			{version: 35, sql: ownerCPUSchema(pg)},
			{version: 36, sql: diskSchema(pg), then: diskTriggers(pg, false)},
			{version: 37, sql: ownNodesSchema(pg), then: ownNodeTriggers(pg)},
			{version: 38, sql: "ALTER TABLE replicas ADD COLUMN IF NOT EXISTS draining BOOLEAN NOT NULL DEFAULT false"},
			{version: 39, sql: movesSchema(pg)},
			{version: 40, sql: replicaNamesSchema(pg)},
			{version: 41, sql: movingIndex, concurrently: true},
			{version: 42, sql: "ALTER TABLE nodes ADD COLUMN IF NOT EXISTS resources TEXT NOT NULL DEFAULT ''"},
			{version: 43, sql: nodeLoadIndex, concurrently: true},
			{version: 44, sql: snapshotKeysSchema(pg)},
			{version: 45, sql: sleepsSchema(pg)},
			{version: 46, sql: nodeLabelsSchema(pg)},
			{version: 47, sql: ownerPoolsSchema(pg)},
			{version: 48, sql: browserTokensSchema(pg)},
			{version: 49, sql: ownLimitsSchema(pg)},
			{version: 50, sql: keyActivitySchema(pg)},
		}
	}
	return []migration{
		{version: 1, sql: sqliteSchema},
		{version: 2, sql: "ALTER TABLE nodes ADD COLUMN snapshots_shared INTEGER NOT NULL DEFAULT 0"},
		{version: 3, sql: "ALTER TABLE sandboxes ADD COLUMN expires_at INTEGER; ALTER TABLE sandboxes ADD COLUMN preview_auth TEXT NOT NULL DEFAULT 'public'"},
		{version: 4, sql: sqliteCoordinationSchema},
		{version: 5, sql: "ALTER TABLE nodes ADD COLUMN token_enc TEXT; CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)"},
		{version: 6, sql: sqliteJoinTokensSchema},
		{version: 7, sql: sqliteNodeTokenSchema},
		{version: 8, sql: alignTemplateSQL},
		{version: 9, sql: sqlitePolicySchema},
		{version: 10, sql: "ALTER TABLE api_keys ADD COLUMN parent_id TEXT NOT NULL DEFAULT ''; " + boundKeyIndex},
		{version: 11, sql: secretsSchema(pg)},
		{version: 12, sql: "ALTER TABLE secrets ADD COLUMN config TEXT NOT NULL DEFAULT ''"},
		{version: 13, sql: "ALTER TABLE sandboxes ADD COLUMN state_reason TEXT NOT NULL DEFAULT ''"},
		{version: 14, sql: "ALTER TABLE sandboxes ADD COLUMN agent_auth TEXT NOT NULL DEFAULT ''; " + authProfilesSchema(pg)},
		{version: 15, sql: listIndexes},
		{version: 16, sql: parentIndex},
		{version: 17, sql: "ALTER TABLE sandboxes ADD COLUMN desktop_link_gen INTEGER NOT NULL DEFAULT 0"},
		{version: 18, sql: webhooksSchema(pg)},
		{version: 19, sql: callsSchema(pg)},
		{version: 20, sql: snapshotsSchema(pg)},
		{version: 21, sql: accessRequestsSchema(pg)},
		{version: 22, sql: adminSchema(pg)},
		{version: 23, sql: ownersSchema(pg)},
		{version: 24, sql: usageSchema(pg)},
		{version: 25, sql: eventsSchema(pg)},
		{version: 26, sql: "ALTER TABLE sandboxes ADD COLUMN name TEXT NOT NULL DEFAULT ''"},
		{version: 27, sql: keyUseSchema(pg)},
		{version: 28, sql: secretUsesSchema(pg)},
		{version: 29, sql: agentDefaultsSchema},
		{version: 30, sql: runsSchema(pg)},
		{version: 31, sql: defaultSizeSchema(pg)},
		{version: 32, sql: queueSchema(pg)},
		{version: 33, sql: ownerUseIndex},
		{version: 34, sql: guardsSchema(pg)},
		{version: 35, sql: ownerCPUSchema(pg)},
		{version: 36, sql: diskSchema(pg), then: diskTriggers(pg, false)},
		{version: 37, sql: ownNodesSchema(pg), then: ownNodeTriggers(pg)},
		{version: 38, sql: "ALTER TABLE replicas ADD COLUMN draining INTEGER NOT NULL DEFAULT 0"},
		{version: 39, sql: movesSchema(pg)},
		{version: 40, sql: replicaNamesSchema(pg)},
		{version: 41, sql: movingIndex},
		{version: 42, sql: "ALTER TABLE nodes ADD COLUMN resources TEXT NOT NULL DEFAULT ''"},
		{version: 43, sql: nodeLoadIndex},
		{version: 44, sql: snapshotKeysSchema(pg)},
		{version: 45, sql: sleepsSchema(pg)},
		{version: 46, sql: nodeLabelsSchema(pg)},
		{version: 47, sql: ownerPoolsSchema(pg)},
		{version: 48, sql: browserTokensSchema(pg)},
		{version: 49, sql: ownLimitsSchema(pg)},
		{version: 50, sql: keyActivitySchema(pg)},
	}
}

// txLock serializes the transactions that lock the same name, until each one
// ends. SQLite write transactions already run one at a time; on Postgres (READ
// COMMITTED) a check followed by a write needs it. The schema is part of the
// key: stores in different schemas of one database are independent.
func (s *SQL) txLock(ctx context.Context, tx *sql.Tx, name string) error {
	if !s.pg {
		return nil
	}
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock("+pgLockKey+")", name)
	return err
}

const pgLockKey = "hashtextextended('safepit/' || current_schema() || '/' || $1::text, 0)"

// splitStatements splits a SQL file into statements, ignoring ';' inside
// string literals and -- line comments.
func splitStatements(src string) []string {
	var out []string
	var b strings.Builder
	inSingle, inDouble, inComment := false, false, false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inComment {
			if c == '\n' {
				inComment = false
				b.WriteByte(c)
			}
			continue
		}
		if !inSingle && !inDouble && c == '-' && i+1 < len(src) && src[i+1] == '-' {
			inComment = true
			i++
			continue
		}
		switch c {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case ';':
			if !inSingle && !inDouble {
				if stmt := strings.TrimSpace(b.String()); stmt != "" {
					out = append(out, stmt)
				}
				b.Reset()
				continue
			}
		}
		b.WriteByte(c)
	}
	if stmt := strings.TrimSpace(b.String()); stmt != "" {
		out = append(out, stmt)
	}
	return out
}

func (s *SQL) Close() error {
	err := s.closeHot()
	if s.rdb != s.db {
		err = errors.Join(err, s.rdb.Close())
	}
	return errors.Join(err, s.db.Close())
}

// ---- API keys ----

func (s *SQL) CreateAPIKey(ctx context.Context, k APIKey) error {
	var one int
	err := s.queryRow(ctx, "SELECT 1 FROM api_keys WHERE id = ? OR hash = ? LIMIT 1", k.ID, k.Hash).Scan(&one)
	if err == nil {
		return ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	_, err = s.exec(ctx,
		"INSERT INTO api_keys (id, owner_id, name, hash, prefix, created_at, revoked_at, policy, sandbox_id, parent_id, last_used_at, last_client) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		k.ID, k.OwnerID, k.Name, k.Hash, k.Prefix, s.timeArg(k.CreatedAt), s.timePtr(k.RevokedAt), k.Policy, k.SandboxID, k.ParentID, s.timePtr(k.LastUsedAt), k.LastClient)
	if isUniqueErr(err) {
		return ErrConflict
	}
	return err
}

const selectAPIKeyCols = "id, owner_id, name, hash, prefix, created_at, revoked_at, policy, sandbox_id, parent_id, last_used_at, last_client"

// scanAPIKey scans selectAPIKeyCols, and what follows them into more.
func scanAPIKey(sc interface{ Scan(...any) error }, more ...any) (APIKey, error) {
	var k APIKey
	var created, revoked, used any
	err := sc.Scan(append([]any{&k.ID, &k.OwnerID, &k.Name, &k.Hash, &k.Prefix, &created, &revoked, &k.Policy, &k.SandboxID, &k.ParentID, &used, &k.LastClient}, more...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, err
	}
	k.CreatedAt = scanTime(created)
	k.RevokedAt, k.LastUsedAt = scanTimePtr(revoked), scanTimePtr(used)
	return k, nil
}

var lookupKeyQuery = "SELECT k." + strings.ReplaceAll(selectAPIKeyCols, ", ", ", k.") + ", " + ownerDecided +
	" FROM api_keys k LEFT JOIN owners o ON o.id = k.owner_id WHERE k.hash = ? AND k.revoked_at IS NULL"

func (s *SQL) LookupAPIKey(ctx context.Context, hash string) (APIKey, error) {
	var row ownerRow
	k, err := scanAPIKey(s.hotRow(ctx, lookupKeyQuery, hash), row.dest()...)
	if err != nil {
		return APIKey{}, err
	}
	k.Owner, err = row.owner(k.OwnerID)
	return k, err
}

func (s *SQL) GetAPIKey(ctx context.Context, id string) (APIKey, error) {
	return scanAPIKey(s.queryRow(ctx, "SELECT "+selectAPIKeyCols+" FROM api_keys WHERE id = ?", id))
}

func (s *SQL) ListAPIKeys(ctx context.Context) ([]APIKey, error) { return s.apiKeys(ctx, "") }

func (s *SQL) apiKeys(ctx context.Context, where string, args ...any) ([]APIKey, error) {
	rows, err := s.query(ctx, "SELECT "+selectAPIKeyCols+" FROM api_keys"+where+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *SQL) RevokeAPIKey(ctx context.Context, id string, at time.Time) error {
	return affected(s.exec(ctx, "UPDATE api_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", s.timeArg(at), id))
}

func (s *SQL) SetAPIKeyPolicy(ctx context.Context, id, policy string) error {
	return affected(s.exec(ctx, "UPDATE api_keys SET policy = ? WHERE id = ?", policy, id))
}

// affected turns an update of no row into ErrNotFound.
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- nodes ----

func (s *SQL) UpsertNode(ctx context.Context, n Node) error {
	wrote, err := s.upsertNode(ctx, s.db, n, nil)
	if err == nil && !wrote {
		err = ErrConflict
	}
	return err
}

// upsertNode writes n, but never over a node of somebody else; with read, only
// over a row that is not revoked and has the token hashes of read.
func (s *SQL) upsertNode(ctx context.Context, db querier, n Node, read *Node) (bool, error) {
	if n.CreatedAt.IsZero() {
		var existing any
		err := db.QueryRowContext(ctx, s.rebind("SELECT created_at FROM nodes WHERE id = ?"), n.ID).Scan(&existing)
		switch {
		case err == nil:
			n.CreatedAt = scanTime(existing)
		case errors.Is(err, sql.ErrNoRows):
			n.CreatedAt = time.Now().UTC()
		default:
			return false, err
		}
	}
	labels, err := labelsText(n.Labels)
	if err != nil {
		return false, err
	}
	q := `INSERT INTO nodes
		(id, url, runtime, capacity, token_hash, token_enc, state, sandboxes, version, cpu_template, snapshots_shared, last_heartbeat, created_at,
		 pending_token_hash, pending_token_enc, pending_token_issued_at, token_issued_at, token_rotate, features, owner_id, resources, labels, built)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			url = excluded.url, runtime = excluded.runtime, capacity = excluded.capacity,
			token_hash = excluded.token_hash, token_enc = excluded.token_enc,
			state = excluded.state, sandboxes = excluded.sandboxes,
			version = excluded.version, cpu_template = excluded.cpu_template,
			snapshots_shared = excluded.snapshots_shared, features = excluded.features, resources = excluded.resources, built = excluded.built,
			labels = CASE WHEN nodes.labels = '' THEN excluded.labels ELSE nodes.labels END,
			last_heartbeat = excluded.last_heartbeat, created_at = excluded.created_at,
			pending_token_hash = excluded.pending_token_hash, pending_token_enc = excluded.pending_token_enc,
			pending_token_issued_at = excluded.pending_token_issued_at,
			token_issued_at = excluded.token_issued_at,
			token_rotate = nodes.token_rotate OR excluded.token_rotate
		WHERE nodes.owner_id = excluded.owner_id`
	if read != nil {
		// A concurrent `sp node revoke`, registration or rotation wins: never
		// bring back a token it replaced.
		q += " AND nodes.state <> 'revoked' AND nodes.token_hash = ? AND nodes.pending_token_hash = ?"
	} else {
		q = strings.Replace(q, "token_rotate = nodes.token_rotate OR excluded.token_rotate", "token_rotate = excluded.token_rotate", 1)
	}
	args := []any{
		n.ID, n.URL, n.Runtime, n.Capacity, n.TokenHash, nullStr(n.TokenEnc), n.State, n.Sandboxes, n.Version,
		n.CPUTemplate, s.boolArg(n.SnapshotsShared), s.timeArg(n.LastHeartbeat), s.timeArg(n.CreatedAt),
		n.PendingTokenHash, nullStr(n.PendingTokenEnc), s.timeArgOrNil(n.PendingTokenIssuedAt),
		s.timeArgOrNil(n.TokenIssuedAt), s.boolArg(n.TokenRotate),
		n.Features, n.OwnerID, n.Resources, labels, n.Built,
	}
	if read != nil {
		args = append(args, read.TokenHash, read.PendingTokenHash)
	}
	res, err := db.ExecContext(ctx, s.rebind(q), args...)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

func selectNodeCols() string {
	return "id, url, runtime, capacity, token_hash, token_enc, state, sandboxes, version, cpu_template, snapshots_shared, last_heartbeat, created_at, pending_token_hash, pending_token_enc, pending_token_issued_at, token_issued_at, token_rotate, cordoned, features, owner_id, resources, labels, built, sleep"
}

func scanNode(sc interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var shared, hb, created any
	var tokenEnc, pendingHash, pendingEnc sql.NullString
	var pendingIssued, tokenIssued, rotate, cordoned any
	var labels string
	err := sc.Scan(&n.ID, &n.URL, &n.Runtime, &n.Capacity, &n.TokenHash, &tokenEnc, &n.State, &n.Sandboxes,
		&n.Version, &n.CPUTemplate, &shared, &hb, &created,
		&pendingHash, &pendingEnc, &pendingIssued, &tokenIssued, &rotate, &cordoned, &n.Features, &n.OwnerID, &n.Resources, &labels, &n.Built, &n.Sleep)
	if err != nil {
		return Node{}, err
	}
	if n.Labels, err = scanLabels(labels); err != nil {
		return Node{}, err
	}
	n.TokenEnc = tokenEnc.String
	n.PendingTokenHash = pendingHash.String
	n.PendingTokenEnc = pendingEnc.String
	if t := scanTimePtr(pendingIssued); t != nil {
		n.PendingTokenIssuedAt = *t
	}
	if t := scanTimePtr(tokenIssued); t != nil {
		n.TokenIssuedAt = *t
	}
	n.TokenRotate, n.Cordoned = scanBool(rotate), scanBool(cordoned)
	n.SnapshotsShared = scanBool(shared)
	n.LastHeartbeat = scanTime(hb)
	n.CreatedAt = scanTime(created)
	return n, nil
}

func (s *SQL) GetNode(ctx context.Context, id string) (Node, error) {
	n, err := scanNode(s.queryRow(ctx, "SELECT "+selectNodeCols()+" FROM nodes WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	return n, err
}

func (s *SQL) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.query(ctx, "SELECT "+selectNodeCols()+" FROM nodes ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Node{}
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ---- templates ----

func (s *SQL) UpsertTemplate(ctx context.Context, t Template) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	_, err := s.exec(ctx, `INSERT INTO templates
		(id, name, rootfs_key, kernel_key, snapshot_key, vcpus, memory_mib, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			name = excluded.name, rootfs_key = excluded.rootfs_key, kernel_key = excluded.kernel_key,
			snapshot_key = excluded.snapshot_key, vcpus = excluded.vcpus, memory_mib = excluded.memory_mib,
			created_at = excluded.created_at`,
		t.ID, t.Name, t.RootfsKey, t.KernelKey, nullStr(t.SnapshotKey), t.VCPUs, t.MemoryMiB, s.timeArg(t.CreatedAt))
	if isUniqueErr(err) {
		return ErrConflict
	}
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func scanTemplate(sc interface{ Scan(...any) error }) (Template, error) {
	var t Template
	var snap sql.NullString
	var created any
	err := sc.Scan(&t.ID, &t.Name, &t.RootfsKey, &t.KernelKey, &snap, &t.VCPUs, &t.MemoryMiB, &created)
	if err != nil {
		return Template{}, err
	}
	t.SnapshotKey = snap.String
	t.CreatedAt = scanTime(created)
	return t, nil
}

// CreateTemplateIfAbsent inserts t unless a template with the same id or
// name exists (ON CONFLICT DO NOTHING); existing rows are never overwritten.
func (s *SQL) CreateTemplateIfAbsent(ctx context.Context, t Template) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	_, err := s.exec(ctx, `INSERT INTO templates
		(id, name, rootfs_key, kernel_key, snapshot_key, vcpus, memory_mib, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`,
		t.ID, t.Name, t.RootfsKey, t.KernelKey, nullStr(t.SnapshotKey), t.VCPUs, t.MemoryMiB, s.timeArg(t.CreatedAt))
	return err
}

func (s *SQL) GetTemplate(ctx context.Context, id string) (Template, error) {
	t, err := scanTemplate(s.queryRow(ctx,
		"SELECT id, name, rootfs_key, kernel_key, snapshot_key, vcpus, memory_mib, created_at FROM templates WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Template{}, ErrNotFound
	}
	return t, err
}

func (s *SQL) ListTemplates(ctx context.Context) ([]Template, error) {
	rows, err := s.query(ctx, "SELECT id, name, rootfs_key, kernel_key, snapshot_key, vcpus, memory_mib, created_at FROM templates ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Template{}
	for rows.Next() {
		t, err := scanTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- sandboxes ----

func (s *SQL) CreateSandbox(ctx context.Context, sb Sandbox) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, s.rebind("SELECT 1 FROM sandboxes WHERE id = ? LIMIT 1"), sb.ID).Scan(&one)
		if err == nil {
			return ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return s.insertSandboxRow(ctx, tx, sb)
	})
}

// insertSandboxRow inserts sb inside an open write transaction.
func (s *SQL) insertSandboxRow(ctx context.Context, tx *sql.Tx, sb Sandbox) error {
	now := time.Now().UTC()
	if sb.CreatedAt.IsZero() {
		sb.CreatedAt = now
	}
	meta, err := encodeMeta(sb.Metadata)
	if err != nil {
		return err
	}
	if err := s.lockUses(ctx, tx, sb.OwnerID, sb.Uses); err != nil {
		return err
	}
	if sb.SecretState, err = s.addUses(ctx, tx, sb.ID, sb.OwnerID, sb.Uses); err != nil {
		return err
	}
	q := `INSERT INTO sandboxes
		(id, owner_id, template_id, node_id, runtime, state, snapshot_key, parent_id, metadata, expires_at, preview_auth, created_at, updated_at, deleted_at,
		 api_key_id, egress_policy, idle_pause_sec, idle_delete_sec, state_reason, agent_auth, desktop_link_gen, vcpus, memory_mib, disk_mib, stored_bytes, from_snapshot, suspended, name, secret_state, run, end_reason, guard_due)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ` + s.metaExpr() + `, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err = tx.ExecContext(ctx, s.rebind(q),
		sb.ID, sb.OwnerID, sb.TemplateID, nullStr(sb.NodeID), sb.Runtime, sb.State,
		nullStr(sb.SnapshotKey), nullStr(sb.ParentID), meta, s.timePtr(sb.ExpiresAt), sb.PreviewAuth,
		s.timeArg(sb.CreatedAt), s.timeArg(now), s.timePtr(sb.DeletedAt),
		sb.APIKeyID, sb.EgressPolicy, sb.IdlePauseSec, sb.IdleDeleteSec, sb.StateReason, sb.AgentAuth, sb.DesktopLinkGen,
		sb.VCPUs, sb.MemoryMiB, sb.DiskMiB, sb.StoredBytes, sb.FromSnapshot, sb.Suspended, sb.Name, sb.SecretState, sb.Run, sb.EndReason, s.boolArg(sb.GuardDue))
	if isUniqueErr(err) {
		return ErrConflict
	}
	return err
}

const selectSandboxCols = "id, owner_id, template_id, node_id, runtime, state, snapshot_key, parent_id, metadata, expires_at, preview_auth, created_at, updated_at, deleted_at, api_key_id, egress_policy, idle_pause_sec, idle_delete_sec, state_reason, agent_auth, desktop_link_gen, vcpus, memory_mib, disk_mib, stored_bytes, from_snapshot, suspended, told_state, told_at, name, secret_state, run, end_reason, guard_due, move_id, move_to, moves, sleep, sleep_n, (SELECT suspended_at FROM owners WHERE owners.id = sandboxes.owner_id)"

func scanSandbox(sc interface{ Scan(...any) error }) (Sandbox, error) {
	var sb Sandbox
	var nodeID, snapKey, parentID, previewAuth sql.NullString
	var metaRaw, expires, created, updated, deleted, due, suspended any
	err := sc.Scan(&sb.ID, &sb.OwnerID, &sb.TemplateID, &nodeID, &sb.Runtime, &sb.State,
		&snapKey, &parentID, &metaRaw, &expires, &previewAuth, &created, &updated, &deleted,
		&sb.APIKeyID, &sb.EgressPolicy, &sb.IdlePauseSec, &sb.IdleDeleteSec, &sb.StateReason, &sb.AgentAuth, &sb.DesktopLinkGen,
		&sb.VCPUs, &sb.MemoryMiB, &sb.DiskMiB, &sb.StoredBytes, &sb.FromSnapshot, &sb.Suspended, &sb.ToldState, &sb.ToldAt, &sb.Name, &sb.SecretState, &sb.Run, &sb.EndReason, &due, &sb.MoveID, &sb.MoveTo, &sb.Moves, &sb.Sleep, &sb.SleepN, &suspended)
	if err != nil {
		return Sandbox{}, err
	}
	sb.NodeID = nodeID.String
	sb.SnapshotKey = snapKey.String
	sb.ParentID = parentID.String
	sb.PreviewAuth = previewAuth.String
	sb.ExpiresAt = scanTimePtr(expires)
	sb.OwnerSuspendedAt = scanTimePtr(suspended)
	sb.GuardDue = scanBool(due)
	sb.Metadata, err = decodeMeta(metaRaw)
	if err != nil {
		return Sandbox{}, err
	}
	sb.CreatedAt = scanTime(created)
	sb.UpdatedAt = scanTime(updated)
	sb.DeletedAt = scanTimePtr(deleted)
	return sb, nil
}

const getSandboxQuery = "SELECT " + selectSandboxCols + " FROM sandboxes WHERE id = ? AND deleted_at IS NULL"

func (s *SQL) GetSandbox(ctx context.Context, id string) (Sandbox, error) {
	sb, err := scanSandbox(s.hotRow(ctx, getSandboxQuery, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Sandbox{}, ErrNotFound
	}
	return sb, err
}

func (s *SQL) GetSandboxes(ctx context.Context, ids []string) ([]Sandbox, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var args []any
	for _, id := range ids {
		args = append(args, id)
	}
	return s.sandboxes(ctx, "SELECT "+selectSandboxCols+" FROM sandboxes WHERE id IN ("+marks(len(ids))+") AND deleted_at IS NULL", args...)
}

func (s *SQL) UpdateSandbox(ctx context.Context, sb Sandbox, evs ...Event) error {
	u, err := s.updateSandbox(sb)
	if err != nil {
		return err
	}
	return s.changeSandbox(ctx, u, evs)
}

// updateSandbox is what UpdateSandbox does.
func (s *SQL) updateSandbox(sb Sandbox) (sandboxUpdate, error) {
	now := time.Now().UTC()
	meta, err := encodeMeta(sb.Metadata)
	if err != nil {
		return sandboxUpdate{}, err
	}
	set := `owner_id = ?, template_id = ?, runtime = ?, snapshot_key = ?,
		node_id = CASE WHEN moves = ? THEN ? ELSE node_id END, state = CASE WHEN moves = ? THEN ? ELSE state END,
		suspended = CASE WHEN moves <> ? OR node_id = ? THEN suspended ELSE '' END,
		guard_due = CASE WHEN moves <> ? OR COALESCE(node_id, '') = ? THEN guard_due ELSE ? END,
		parent_id = ?, metadata = ` + s.metaExpr() + `, preview_auth = ?, updated_at = ?, deleted_at = ?`
	return sandboxUpdate{id: sb.ID, set: set, setArgs: []any{
		sb.OwnerID, sb.TemplateID, sb.Runtime, nullStr(sb.SnapshotKey),
		sb.Moves, nullStr(sb.NodeID), sb.Moves, sb.State, sb.Moves, sb.NodeID,
		sb.Moves, sb.NodeID, s.boolArg(true),
		nullStr(sb.ParentID), meta, sb.PreviewAuth, s.timeArg(now), s.timePtr(sb.DeletedAt)}}, nil
}

func (s *SQL) ChangeSandbox(ctx context.Context, id string, c SandboxChange) error {
	now := s.timeArg(time.Now().UTC())
	set, where, args := "updated_at = ?", "id = ? AND deleted_at IS NULL AND state <> 'error'", []any{now}
	if c.Name != nil {
		set, args = set+", name = ?", append(args, *c.Name)
	}
	if c.Expires {
		set, args = set+", expires_at = ?, end_reason = ''", append(args, s.timePtr(c.ExpiresAt))
	}
	if c.IdlePauseSec != nil {
		set, args = set+", idle_pause_sec = ?, guard_due = ?", append(args, *c.IdlePauseSec, s.boolArg(true))
	}
	args = append(args, id)
	if c.Expires {
		where, args = where+" AND (expires_at IS NULL OR expires_at > ?)", append(args, now)
	}
	return affected(s.exec(ctx, "UPDATE sandboxes SET "+set+" WHERE "+where, args...))
}

func (s *SQL) RevokeDesktopLinks(ctx context.Context, id string) error {
	return affected(s.exec(ctx, "UPDATE sandboxes SET desktop_link_gen = desktop_link_gen + 1, updated_at = ? WHERE id = ? AND deleted_at IS NULL",
		s.timeArg(time.Now().UTC()), id))
}

func (s *SQL) ListSandboxes(ctx context.Context, ownerID string) ([]Sandbox, error) {
	q := "SELECT " + selectSandboxCols + " FROM sandboxes WHERE deleted_at IS NULL"
	var args []any
	if ownerID != "" {
		q += " AND owner_id = ?"
		args = append(args, ownerID)
	}
	return s.sandboxes(ctx, q+" ORDER BY created_at, id", args...)
}

func (s *SQL) ListSandboxPage(ctx context.Context, p SandboxPage) ([]Sandbox, error) {
	q, args := s.pageQuery(p)
	return s.sandboxes(ctx, q, args...)
}

func (s *SQL) pageQuery(p SandboxPage) (q string, args []any) {
	q = "SELECT " + selectSandboxCols + " FROM sandboxes WHERE deleted_at IS NULL AND owner_id = ?"
	args = append(args, p.OwnerID)
	if p.APIKeyID != "" {
		q += " AND api_key_id = ?"
		args = append(args, p.APIKeyID)
	}
	if s.pg && len(p.Metadata) > 0 {
		meta, err := encodeMeta(p.Metadata)
		if err == nil { // a map of strings always is JSON
			q += " AND metadata @> CAST(? AS jsonb)"
			args = append(args, meta)
		}
	} else {
		for _, k := range slices.Sorted(maps.Keys(p.Metadata)) {
			q += " AND EXISTS (SELECT 1 FROM json_each(sandboxes.metadata) m WHERE m.key = ? AND m.value = ?)"
			args = append(args, k, p.Metadata[k])
		}
	}
	if p.After.ID != "" {
		q += " AND (created_at, id) > (?, ?)"
		args = append(args, s.timeArg(p.After.CreatedAt), p.After.ID)
	}
	return q + " ORDER BY created_at, id LIMIT ?", append(args, p.Limit)
}

const nodeSandboxesQuery = "SELECT " + selectSandboxCols + " FROM sandboxes WHERE deleted_at IS NULL AND node_id = ?"

func (s *SQL) ListNodeSandboxes(ctx context.Context, nodeID string) ([]Sandbox, error) {
	return s.sandboxes(ctx, nodeSandboxesQuery, nodeID)
}

// nodeStatesQuery has the states that NoteStates may change.
const nodeStatesQuery = "SELECT id, state FROM sandboxes WHERE node_id = ? AND state IN ('running', 'paused', 'hibernated') AND deleted_at IS NULL AND move_id = ''"

func (s *SQL) NoteStates(ctx context.Context, nodeID string, states map[string]string) error {
	if len(states) == 0 {
		return nil
	}
	q, args := nodeStatesQuery, []any{nodeID}
	if len(states) <= 100 { // what one event says is no reason to read all of the node
		q += " AND id IN (" + marks(len(states)) + ")"
		for id := range states {
			args = append(args, id)
		}
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	was, changed := map[string]string{}, []string{}
	for rows.Next() {
		var sb Sandbox
		if err := rows.Scan(&sb.ID, &sb.State); err != nil {
			return err
		}
		if sb.slept(states[sb.ID]) != "" {
			was[sb.ID], changed = sb.State, append(changed, sb.ID)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	slices.Sort(changed)
	for _, id := range changed { // few: it is once for each time that one sleeps
		if _, err := s.exec(ctx, "UPDATE sandboxes SET state = ?, updated_at = ? WHERE id = ? AND node_id = ? AND state = ? AND deleted_at IS NULL AND move_id = ''",
			states[id], s.timeArg(time.Now().UTC()), id, nodeID, was[id]); err != nil {
			return err
		}
	}
	return nil
}

// One that moves needs its place on both nodes. A size of 0 is not known, and
// counts as proto.RoomOf says.
var loadByNodeQuery = func() string {
	vcpus := fmt.Sprintf("CASE WHEN vcpus > 0 THEN vcpus ELSE %d END", proto.DefaultVCPUs)
	memory := fmt.Sprintf("CASE WHEN memory_mib > 0 THEN memory_mib ELSE %d END", proto.DefaultMemoryMiB)
	return "SELECT node_id, state, COUNT(*), SUM(" + vcpus + "), SUM(" + memory + ") FROM sandboxes WHERE deleted_at IS NULL AND node_id IS NOT NULL AND state <> 'lost' GROUP BY node_id, state " +
		"UNION ALL SELECT move_to, state, 1, " + vcpus + ", " + memory + " FROM sandboxes WHERE deleted_at IS NULL AND move_id <> '' AND state <> 'lost'"
}()

func (s *SQL) LoadByNode(ctx context.Context) (map[string]NodeLoad, error) {
	rows, err := s.query(ctx, loadByNodeQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]NodeLoad{}
	for rows.Next() {
		var id, state string
		var n int
		var room proto.Room
		if err := rows.Scan(&id, &state, &n, &room.VCPUs, &room.MemoryMiB); err != nil {
			return nil, err
		}
		out[id] = out[id].with(state, n, room)
	}
	return out, rows.Err()
}

func (s *SQL) EgressByNode(ctx context.Context) (map[string]int64, error) {
	rate := "json_extract(o.limits, '$.egress_rate.bytes_per_sec')"
	if s.pg {
		rate = "(o.limits::jsonb #>> '{egress_rate,bytes_per_sec}')::bigint"
	}
	// The LIKE spares most owners the look into their JSON.
	rows, err := s.query(ctx, `SELECT s.node_id, CAST(SUM(`+rate+`) AS BIGINT) FROM sandboxes s JOIN owners o ON o.id = s.owner_id
		WHERE s.deleted_at IS NULL AND s.node_id IS NOT NULL AND s.state = 'running' AND o.limits LIKE '%"egress_rate"%' GROUP BY s.node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var sum sql.NullInt64
		if err := rows.Scan(&id, &sum); err != nil {
			return nil, err
		}
		if sum.Int64 > 0 {
			out[id] = sum.Int64
		}
	}
	return out, rows.Err()
}

// sandboxes returns the rows of a query for selectSandboxCols.
func (s *SQL) sandboxes(ctx context.Context, q string, args ...any) ([]Sandbox, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Sandbox{}
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sb)
	}
	return out, rows.Err()
}

func (s *SQL) DeleteSandbox(ctx context.Context, id string, evs ...Event) error {
	now := time.Now().UTC()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := affected(tx.ExecContext(ctx, s.rebind(
			"UPDATE sandboxes SET deleted_at = ?, state = 'destroyed', updated_at = ? WHERE id = ? AND deleted_at IS NULL"),
			s.timeArg(now), s.timeArg(now), id)); err != nil {
			return err
		}
		// The second condition lets the partial index serve the first.
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM api_keys WHERE sandbox_id = ? AND sandbox_id <> ''"), id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM access_requests WHERE sandbox_id = ?"), id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM sandbox_queue WHERE sandbox_id = ?"), id); err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
}

func (s *SQL) MarkSandboxLost(ctx context.Context, id, reason string, evs ...Event) (bool, error) {
	err := s.changeSandbox(ctx, sandboxUpdate{
		id: id, set: "state = 'lost', state_reason = ?, updated_at = ?", setArgs: []any{reason, s.timeArg(time.Now().UTC())},
		and: "state IN ('running', 'paused', 'hibernated')",
	}, evs)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ---- usage ----

func (s *SQL) AppendUsage(ctx context.Context, e UsageEvent) error {
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	if e.Quantity == 0 {
		e.Quantity = 1
	}
	err := s.writeRow(ctx,
		"INSERT INTO usage_events (sandbox_id, owner_id, kind, quantity, at) VALUES (?, ?, ?, ?, ?) RETURNING id",
		e.SandboxID, e.OwnerID, e.Kind, e.Quantity, s.timeArg(e.At)).Scan(&e.ID)
	if err == nil {
		s.boundWAL(ctx)
	}
	return err
}

func (s *SQL) AppendUsageAgain(ctx context.Context, e UsageEvent) error {
	var one int
	err := s.queryRow(ctx, "SELECT 1 FROM usage_events WHERE owner_id = ? AND at = ? AND sandbox_id = ? AND kind = ? LIMIT 1",
		e.OwnerID, s.timeArg(e.At), e.SandboxID, e.Kind).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return s.AppendUsage(ctx, e)
	}
	return err
}

func (s *SQL) ListUsage(ctx context.Context, sandboxID string) ([]UsageEvent, error) {
	q := "SELECT id, sandbox_id, owner_id, kind, quantity, at FROM usage_events"
	var args []any
	if sandboxID != "" {
		q += " WHERE sandbox_id = ?"
		args = append(args, sandboxID)
	}
	q += " ORDER BY id"
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageEvent{}
	for rows.Next() {
		var e UsageEvent
		var at any
		if err := rows.Scan(&e.ID, &e.SandboxID, &e.OwnerID, &e.Kind, &e.Quantity, &at); err != nil {
			return nil, err
		}
		e.At = scanTime(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Shared marks the SQL store as shareable between processes (HA).
func (s *SQL) Shared() bool { return true }

var (
	_ Store       = (*SQL)(nil)
	_ SharedStore = (*SQL)(nil)
)

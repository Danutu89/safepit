package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

// withParam adds a parameter to a postgres:// DSN.
func withParam(t *testing.T, dsn, name, value string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set(name, value)
	u.RawQuery = q.Encode()
	return u.String()
}

func rawDB(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func closed(t *testing.T, s store.Store, err error) {
	t.Helper()
	if err == nil {
		err = s.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Opening a database whose schema is up to date takes no lock and writes
// nothing: it must not wait for whoever writes.
func TestOpeningAnUpToDateDatabaseOnlyReads(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "s.db")
		s, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		conn, err := rawDB(t, "sqlite", store.NewSQLiteDSN(path)).Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		mustExec(t, conn, "BEGIN IMMEDIATE")
		start := time.Now()
		other, err := store.OpenSQLite(path)
		closed(t, other, err)
		if took := time.Since(start); took > 3*time.Second { // busy_timeout is 5 s
			t.Errorf("it waited %v for the writer", took)
		}
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := postgresSchema(t)
		s, err := store.OpenPostgres(dsn)
		closed(t, s, err)
		s, err = store.OpenPostgres(withParam(t, dsn, "default_transaction_read_only", "on"))
		closed(t, s, err)
	})
}

// A migration that needs a table which somebody reads for long waits a little
// at a time: everybody else gets to the table in between.
func TestMigrationLetsOthersThrough(t *testing.T) {
	dsn := postgresSchema(t)
	s, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := rawDB(t, "pgx", dsn)
	mustExec(t, db, "DELETE FROM schema_migrations WHERE version >= 26") // the first is of sandboxes

	slow, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Rollback()
	mustExec(t, slow, "SELECT * FROM sandboxes")

	const timeout = 500 * time.Millisecond
	migrated := make(chan error, 1)
	go func() {
		m, err := store.OpenWith(t.Context(), dsn, store.MigrateOptions{LockTimeout: timeout})
		if err == nil {
			err = m.Close()
		}
		migrated <- err
	}()
	var slowest time.Duration
	reads := 0
	for start := time.Now(); time.Since(start) < 5*timeout; reads++ {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		before := time.Now()
		_, err := s.ListSandboxes(ctx, "o")
		cancel()
		slowest = max(slowest, time.Since(before))
		if err != nil {
			t.Fatalf("a read beside the migration, after %v: %v", time.Since(before), err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-migrated:
		t.Fatalf("the migration did not wait for the slow read: %v", err)
	default:
	}
	t.Logf("%d reads, the slowest took %v", reads, slowest)
	if slowest > 2*timeout {
		t.Errorf("a read waited %v", slowest)
	}
	slow.Rollback()
	select {
	case err := <-migrated:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Error("the migration does not end after the slow read has")
	}
}

// databases runs fn on an empty SQLite file and an empty schema of Postgres.
func databases(t *testing.T, fn func(t *testing.T, driver, dsn, raw string)) {
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "s.db")
		fn(t, "sqlite", "sqlite:"+path, store.NewSQLiteDSN(path))
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := postgresSchema(t)
		fn(t, "pgx", dsn, dsn)
	})
}

// schemaOf lists the tables, columns, constraints and indexes of a database.
func schemaOf(t *testing.T, driver, raw string) (out []string) {
	t.Helper()
	db := rawDB(t, driver, raw)
	queries := []string{"SELECT type || ' ' || name || ': ' || COALESCE(sql, '') FROM sqlite_master ORDER BY type, name"}
	if driver == "pgx" {
		queries = []string{
			`SELECT table_name || '.' || column_name || ' ' || ordinal_position || ' ' || data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '')
				FROM information_schema.columns WHERE table_schema = current_schema() ORDER BY 1`,
			`SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = current_schema()::regnamespace ORDER BY 1`,
			`SELECT pg_get_indexdef(i.indexrelid) || ' ' || i.indisvalid || i.indisready FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
				WHERE c.relnamespace = current_schema()::regnamespace ORDER BY 1`,
		}
		var schema string
		if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
			t.Fatal(err)
		}
		defer func() {
			for i := range out {
				out[i] = strings.ReplaceAll(out[i], schema+".", "")
			}
		}()
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// A database that an older version made ends with the schema of a new one,
// whichever version it was, and nothing that was in it is lost.
func TestOldDatabasesEndWithTheSameSchema(t *testing.T) {
	if !store.SameMigrations() {
		t.Error("SQLite and Postgres have different migrations")
	}
	if err := store.OnlyIndexes(); err != nil {
		t.Error(err)
	}
	newest := store.NewestMigration()
	var want map[string][]string
	for version := newest; version > 0; version-- {
		t.Run(fmt.Sprint("from ", version), func(t *testing.T) {
			databases(t, func(t *testing.T, driver, dsn, raw string) {
				if driver == "pgx" && !slices.Contains([]int{newest, 32, 15, 14, 8, 1}, version) {
					return // the others only run less of the same
				}
				if version == newest {
					if want == nil {
						want = map[string][]string{}
					}
					s, err := store.Open(dsn)
					closed(t, s, err)
					if want[driver] = schemaOf(t, driver, raw); len(want[driver]) < 20 {
						t.Fatalf("a new database has only %q", want[driver])
					}
					return
				}
				old, err := store.OpenAsVersion(t.Context(), dsn, version, store.MigrateOptions{})
				closed(t, old, err)
				at := "0"
				if driver == "pgx" {
					at = "now()"
				}
				mustExec(t, rawDB(t, driver, raw), "INSERT INTO api_keys (id, owner_id, hash, prefix, created_at) VALUES ('k', 'o', 'h', 'p', "+at+")")

				var done []int
				s, err := store.OpenWith(t.Context(), dsn, store.MigrateOptions{Progress: func(p store.MigrationProgress) {
					if p.Retry != nil {
						t.Errorf("migration %d waited: %v", p.Version, p.Retry)
					}
					done = append(done, p.Version)
				}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.LookupAPIKey(t.Context(), "h"); err != nil {
					t.Errorf("the key is lost: %v", err)
				}
				closed(t, s, nil)
				if !slices.Equal(done, store.MigrationsAfter(version)) {
					t.Errorf("it says that it ran %v", done)
				}
				if got := schemaOf(t, driver, raw); !slices.Equal(got, want[driver]) {
					for i := range max(len(got), len(want[driver])) {
						if i >= len(got) || i >= len(want[driver]) || got[i] != want[driver][i] {
							t.Fatalf("line %d differs:\n%q\n%q", i, got[min(i, len(got)-1)], want[driver][min(i, len(want[driver])-1)])
						}
					}
				}
			})
		})
	}
}

// The same for a database of the first release, whose tables had fewer columns
// to begin with. They end in another order, which nothing looks at.
func TestFirstReleaseEndsWithTheSameSchema(t *testing.T) {
	// Without the place of a column in its table.
	columns := regexp.MustCompile(`^(\S+\.\S+ )\d+ `)
	sorted := func(lines []string) []string {
		for i, l := range lines {
			lines[i] = columns.ReplaceAllString(l, "$1")
		}
		slices.Sort(lines)
		return lines
	}
	fresh, old := postgresSchema(t), postgresSchema(t)
	s, err := store.OpenPostgres(fresh)
	closed(t, s, err)
	storetest.MakeOld(t, "pgx", rawDB(t, "pgx", old))
	if now, err := store.CheckSchema(t.Context(), old); err != nil || now.Current != storetest.OldSchema || now.Empty {
		t.Fatalf("the old database: %+v %v", now, err)
	}
	s, err = store.OpenPostgres(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupAPIKey(t.Context(), "h"); err != nil {
		t.Errorf("the key is lost: %v", err)
	}
	closed(t, s, nil)
	got, want := sorted(schemaOf(t, "pgx", old)), sorted(schemaOf(t, "pgx", fresh))
	for _, l := range got {
		if !slices.Contains(want, l) {
			t.Errorf("only in the old one: %s", l)
		}
	}
	for _, l := range want {
		if !slices.Contains(got, l) {
			t.Errorf("only in a new one: %s", l)
		}
	}
}

// A migration that never gets its lock gives up, says so, and leaves what the
// ones before it did.
func TestMigrationGivesUp(t *testing.T) {
	dsn := postgresSchema(t)
	old, err := store.OpenAsVersion(t.Context(), dsn, 23, store.MigrateOptions{})
	closed(t, old, err)
	db := rawDB(t, "pgx", dsn)
	slow, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Rollback()
	mustExec(t, slow, "SELECT * FROM sandboxes") // 24 doesn't need it, 25 does

	tries := 0
	_, err = store.OpenWith(t.Context(), dsn, store.MigrateOptions{LockTimeout: 10 * time.Millisecond, Progress: func(p store.MigrationProgress) {
		if p.Retry != nil {
			tries++
		}
	}})
	if err == nil || !strings.Contains(err.Error(), "migration 25 of event_stream, events, sandboxes: gave up after 60 tries") || tries != 59 {
		t.Fatalf("after %d tries: %v", tries, err)
	}
	if now, err := store.CheckSchema(t.Context(), dsn); err != nil || now.Current != 24 {
		t.Errorf("schema %d, want 24: %v", now.Current, err)
	}
	// Whoever starts it can stop it too.
	ctx, cancel := context.WithCancel(t.Context())
	_, err = store.OpenWith(ctx, dsn, store.MigrateOptions{LockTimeout: time.Second, Progress: func(store.MigrationProgress) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("stopped: %v", err)
	}
	slow.Rollback()
	s, err := store.OpenPostgres(dsn)
	closed(t, s, err)
}

// Statements of one migration that wait for several tables make others wait
// for the first of them no longer than one timeout.
func TestStatementsShareTheLockTimeout(t *testing.T) {
	dsn := postgresSchema(t)
	s, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	slow, err := rawDB(t, "pgx", dsn).BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Rollback()
	mustExec(t, slow, "SELECT * FROM nodes")
	const timeout = time.Second
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		// The first table is free at once, and then kept until the second is.
		m, err := store.OpenWithMigration(ctx, dsn, "ALTER TABLE sandboxes ADD COLUMN x TEXT; SELECT pg_sleep(0.8); ALTER TABLE nodes ADD COLUMN x TEXT", false,
			store.MigrateOptions{LockTimeout: timeout})
		if err == nil {
			err = m.Close()
		}
		done <- err
	}()
	var slowest time.Duration
	for start := time.Now(); time.Since(start) < 2500*time.Millisecond; time.Sleep(5 * time.Millisecond) {
		before := time.Now()
		if _, err := s.ListSandboxes(t.Context(), "o"); err != nil {
			t.Fatal(err)
		}
		slowest = max(slowest, time.Since(before))
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("the migration: %v", err)
	}
	if slowest < 500*time.Millisecond || slowest > 1600*time.Millisecond { // two timeouts would be 1.8 s
		t.Errorf("a read waited %v", slowest)
	}
}

func indexIsValid(t *testing.T, db *sql.DB, name string) (valid bool) {
	t.Helper()
	err := db.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)", name).Scan(&valid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return valid
}

// An index of a table in use stops nobody who writes, and one that was
// interrupted is made again.
func TestIndexesAreMadeBesideWrites(t *testing.T) {
	dsn := postgresSchema(t)
	old, err := store.OpenAsVersion(t.Context(), dsn, 32, store.MigrateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := old.UpsertTemplate(t.Context(), store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	db := rawDB(t, "pgx", dsn)
	busy, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Rollback()
	mustExec(t, busy, "UPDATE sandboxes SET name = name") // holds the lock of a write

	open := func(ctx context.Context) chan error {
		done := make(chan error, 1)
		go func() {
			s, err := store.OpenWith(ctx, dsn, store.MigrateOptions{})
			if err == nil {
				err = s.Close()
			}
			done <- err
		}()
		return done
	}
	exists := func() (n int) {
		if err := db.QueryRow("SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'sandboxes_owner_use'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := open(ctx)
	for deadline := time.Now().Add(20 * time.Second); exists() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the index is not begun beside a transaction that writes")
		}
	}
	for i := range 20 {
		before := time.Now()
		mustExec(t, db, "INSERT INTO sandboxes (id, owner_id, template_id, runtime, state, created_at, updated_at) VALUES ('"+fmt.Sprint("s", i)+"', 'o', 'base', 'local', 'running', now(), now())")
		if took := time.Since(before); took > time.Second {
			t.Errorf("a create waited %v for the index", took)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted: %v", err)
	}
	if exists() != 1 || indexIsValid(t, db, "sandboxes_owner_use") {
		t.Fatal("the interrupted index is not there as an invalid one, so this tests nothing")
	}
	done = open(t.Context())
	time.Sleep(200 * time.Millisecond)
	busy.Rollback()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the index is not made after the transaction has ended")
	}
	if !indexIsValid(t, db, "sandboxes_owner_use") {
		t.Error("the index is not valid")
	}
}

// Replicas that start together on a database in use take turns. A program that
// waited for that inside the database would hold up the index that the other
// one makes, for ever.
func TestReplicasTakeTurnsToMigrate(t *testing.T) {
	databases(t, func(t *testing.T, driver, dsn, raw string) {
		old, err := store.OpenAsVersion(t.Context(), dsn, 14, store.MigrateOptions{})
		closed(t, old, err)
		var ran atomic.Int64
		errs := make(chan error, 6)
		start := make(chan struct{})
		for range cap(errs) {
			go func() {
				<-start
				s, err := store.OpenWith(t.Context(), dsn, store.MigrateOptions{Progress: func(p store.MigrationProgress) {
					if p.Retry != nil {
						t.Errorf("migration %d had to be tried again: %v", p.Version, p.Retry)
					}
					ran.Add(1)
				}})
				if err == nil {
					err = s.Close()
				}
				errs <- err
			}()
		}
		close(start)
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
		if want := int64(len(store.MigrationsAfter(14))); ran.Load() != want {
			t.Errorf("%d migrations ran, want each of the %d once", ran.Load(), want)
		}
	})
}

// A program that may not migrate makes the schema of an empty database, works
// with one that is up to date or newer, and refuses one that is behind.
func TestOnlyNewDatabases(t *testing.T) {
	databases(t, func(t *testing.T, driver, dsn, raw string) {
		only := store.MigrateOptions{OnlyNew: true}
		empty, err := store.CheckSchema(t.Context(), dsn)
		if err != nil || !empty.Empty || empty.Current != 0 || len(empty.Missing) != len(store.MigrationsAfter(0)) {
			t.Errorf("empty: %+v %v", empty, err)
		}
		errs := make(chan error, 4)
		for range cap(errs) {
			go func() {
				s, err := store.OpenAsVersion(t.Context(), dsn, 31, only)
				if err == nil {
					err = s.Close()
				}
				errs <- err
			}()
		}
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Errorf("an empty database: %v", err)
			}
		}
		_, err = store.OpenWith(t.Context(), dsn, only)
		var behind *store.SchemaError
		if !errors.As(err, &behind) || behind.Current != 31 || behind.Newest != store.NewestMigration() || !strings.Contains(err.Error(), "sp migrate") {
			t.Fatalf("a database that is behind: %v", err)
		}
		now, err := store.CheckSchema(t.Context(), dsn)
		if err != nil || now.Empty || now.Current != 31 || now.Missing[0].Version != 32 || !slices.Contains(now.Missing[0].Tables, "sandbox_queue") {
			t.Errorf("behind: %+v %v", now, err)
		}
		s, err := store.Open(dsn)
		closed(t, s, err)
		s, err = store.OpenWith(t.Context(), dsn, only)
		closed(t, s, err)
		older, err := store.OpenAsVersion(t.Context(), dsn, 31, only)
		closed(t, older, err)

		// A table without its migrations is somebody's data, not an empty database.
		mustExec(t, rawDB(t, driver, raw), "DELETE FROM schema_migrations")
		if _, err = store.OpenWith(t.Context(), dsn, only); !errors.As(err, &behind) {
			t.Errorf("without its migrations: %v", err)
		}
	})
}

// The database says which schema a program must know at least.
func TestMinSchema(t *testing.T) {
	databases(t, func(t *testing.T, driver, dsn, raw string) {
		s, err := store.Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		settings, newest := s.(store.SettingsStore), store.NewestMigration()
		if v, err := settings.GetSetting(t.Context(), "min_schema"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a new database already says %q: %v", v, err)
		}
		for _, tc := range []struct {
			min   string
			knows int
			ok    bool
		}{
			{"31", 31, true}, {"32", 32, true}, {"32", 31, false},
			{fmt.Sprint(newest), newest, true}, {fmt.Sprint(newest + 1), newest, false}, {"many", newest, false},
		} {
			if err := settings.SetSetting(t.Context(), "min_schema", tc.min); err != nil {
				t.Fatal(err)
			}
			old, err := store.OpenAsVersion(t.Context(), dsn, tc.knows, store.MigrateOptions{})
			if tc.ok {
				closed(t, old, err)
				continue
			}
			if err == nil {
				old.Close()
			}
			var refused *store.SchemaError
			if err == nil || tc.min != "many" && (!errors.As(err, &refused) || !strings.Contains(err.Error(), "use a newer version")) {
				t.Errorf("min_schema %s, a program that knows %d: %v", tc.min, tc.knows, err)
			}
		}
		if _, err := store.CheckSchema(t.Context(), dsn); err == nil {
			t.Error("the check says nothing about a min_schema that it can't read")
		}
	})
}

// The check changes nothing, not even by making a file.
func TestCheckSchemaMakesNoFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	if _, err := store.CheckSchema(t.Context(), "sqlite:"+path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it made a database: %v", err)
	}
	for _, dsn := range []string{"memory", "file:" + path, "mysql://u:hunter2@h/d"} {
		if _, err := store.CheckSchema(t.Context(), dsn); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", store.DSNKind(dsn), err)
		}
	}
}

func backups(t *testing.T, path string) []string {
	t.Helper()
	all, err := filepath.Glob(path + "*.bak*")
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// A SQLite database is copied before it is migrated: whole, private, and what
// was in it can be opened by the version before.
func TestBackupBeforeAMigration(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "real.db")
	old, err := store.OpenAsVersion(ctx, "sqlite:"+path, 32, store.MigrateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close() // a server that still runs: its last writes are in the WAL
	if err := old.CreateAPIKey(ctx, store.APIKey{ID: "k", OwnerID: "o", Hash: "h"}); err != nil {
		t.Fatal(err)
	}
	if b := backups(t, path); len(b) != 0 {
		t.Fatalf("a new database has backups: %q", b)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	strangers := []string{path + ".schema-1.bak", path + ".schema-1.20200101T000000Z.bak.gz", filepath.Join(dir, "other.db.schema-1.20200101T000000Z.bak")}
	older := []string{path + ".schema-9.20200101T000000Z.bak", path + ".schema-30.20200102T000000Z.bak", path + ".backup.part"}
	for _, name := range append(slices.Clone(strangers), older...) {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var copied string
	s, err := store.OpenWith(ctx, "sqlite:"+link, store.MigrateOptions{BackedUp: func(p string) { copied = p }})
	closed(t, s, err)
	if want, _ := filepath.EvalSymlinks(path); !strings.HasPrefix(copied, want+".schema-32.") {
		t.Fatalf("the backup is %q", copied)
	}
	if fi, err := os.Stat(copied); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the backup: %v %v", fi.Mode(), err)
	}
	for _, gone := range []string{older[0], older[2]} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	for _, kept := range append(strangers, older[1]) {
		if _, err := os.Stat(kept); err != nil {
			t.Error(err)
		}
	}
	if now, err := store.CheckSchema(ctx, "sqlite:"+copied); err != nil || now.Current != 32 {
		t.Errorf("the backup has schema %d, want 32: %v", now.Current, err)
	}
	back, err := store.OpenAsVersion(ctx, "sqlite:"+copied, 32, store.MigrateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	// Not through back: its statements are those of the newest schema.
	var keys int
	if err := rawDB(t, "sqlite", "file:"+copied).QueryRow("SELECT COUNT(*) FROM api_keys WHERE hash = 'h'").Scan(&keys); err != nil || keys != 1 {
		t.Errorf("the key is not in the backup: %d %v", keys, err)
	}
	// Nothing to migrate, nothing to copy.
	copied = ""
	s, err = store.OpenWith(ctx, "sqlite:"+link, store.MigrateOptions{BackedUp: func(p string) { copied = p }})
	closed(t, s, err)
	if copied != "" {
		t.Errorf("it made %s", copied)
	}
}

// Without a backup nothing is migrated, unless that was asked for. One whose
// migration then failed is of no use, and doesn't push out an older one.
func TestBackupFails(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "s.db")
	dsn := "sqlite:" + path
	old, err := store.OpenAsVersion(ctx, dsn, 32, store.MigrateOptions{})
	closed(t, old, err)
	schema := func(want int) {
		t.Helper()
		if now, err := store.CheckSchema(ctx, dsn); err != nil || now.Current != want {
			t.Errorf("schema %d, want %d: %v", now.Current, want, err)
		}
	}
	undo := store.FreeDisk(1 << 20)
	_, err = store.Open(dsn)
	undo()
	if err == nil || !strings.Contains(err.Error(), "--no-backup") || !strings.Contains(err.Error(), "1 MiB are free") {
		t.Errorf("a full disk: %v", err)
	}
	schema(32)
	if _, err := store.OpenWithMigration(ctx, dsn, "ALTER TABLE nothing ADD COLUMN x TEXT", false, store.MigrateOptions{}); err == nil {
		t.Error("a broken migration went through")
	}
	schema(32)
	if b := backups(t, path); len(b) != 0 {
		t.Errorf("backups of nothing: %q", b)
	}
	s, err := store.OpenWith(ctx, dsn, store.MigrateOptions{NoBackup: true})
	closed(t, s, err)
	schema(store.NewestMigration())
	if b := backups(t, path); len(b) != 0 {
		t.Errorf("backups nobody wanted: %q", b)
	}
}

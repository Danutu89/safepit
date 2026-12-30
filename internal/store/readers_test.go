package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func inBackground(wg *sync.WaitGroup, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		fn()
	}()
}

func openWithSandbox(t *testing.T, path string) *store.SQL {
	t.Helper()
	s, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := t.Context()
	if err := s.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o1", Hash: "h1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandbox(ctx, store.Sandbox{ID: "s1", OwnerID: "o1", NodeID: "n1", TemplateID: "base", Runtime: "local", State: proto.StateRunning}); err != nil {
		t.Fatal(err)
	}
	return s
}

// What a request reads does not wait for a write of another one, which ends
// with a flush to the disk.
func TestReadsDoNotWaitForAWrite(t *testing.T) {
	s := openWithSandbox(t, filepath.Join(t.TempDir(), "s.db"))
	hour := time.Now().UTC().Truncate(time.Hour)
	reads := []storeOp{
		{"API key", func(ctx context.Context, s *store.SQL) error { return second(s.LookupAPIKey(ctx, "h1")) }},
		{"sandbox", func(ctx context.Context, s *store.SQL) error {
			sb, err := s.GetSandbox(ctx, "s1")
			if err == nil && sb.Name != "" {
				t.Errorf("a read sees a write that is not committed: name %q", sb.Name)
			}
			return err
		}},
		{"sandboxes", func(ctx context.Context, s *store.SQL) error { return second(s.ListSandboxes(ctx, "o1")) }},
		{"owner", func(ctx context.Context, s *store.SQL) error { return second(s.GetOwner(ctx, "o1")) }},
		{"queue", func(ctx context.Context, s *store.SQL) error { return second(s.ListQueued(ctx, "")) }},
		{"queue of an owner", func(ctx context.Context, s *store.SQL) error { return second(s.ListQueued(ctx, "o1")) }},
		{"live sandboxes", func(ctx context.Context, s *store.SQL) error { return second(s.LiveSandboxes(ctx, "o1")) }},
		{"usage", func(ctx context.Context, s *store.SQL) error {
			return second(s.SumUsage(ctx, store.UsageQuery{From: hour, To: hour.Add(time.Hour), Limit: 10}))
		}},
		{"events", func(ctx context.Context, s *store.SQL) error {
			return second(s.ListEvents(ctx, store.EventQuery{Limit: 10}))
		}},
	}
	// The limit is only for a read that waits: it would wait for ever.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := store.InWrite(t.Context(), s, func() error {
		for _, r := range reads {
			if err := r.run(ctx, s); err != nil {
				t.Errorf("%s, during a write: %v", r.name, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if sb, err := s.GetSandbox(t.Context(), "s1"); err != nil || sb.Name != "not yet" {
		t.Fatalf("after the commit: name %q, %v", sb.Name, err)
	}
}

// The WAL starts again from its beginning only when nobody reads from it, and
// with more than one reader there may always be somebody. It is held to a size
// even so.
func TestReadersDoNotLetTheWALGrow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openWithSandbox(t, path)
	ctx, stop := context.WithCancel(t.Context())
	started, ended := make(chan struct{}), make(chan error, 1)
	go func() { // one read begins before the other ends, all the time
		ended <- store.AlwaysReading(ctx, s, sync.OnceFunc(func() { close(started) }))
	}()
	<-started
	const limit = 4 << 20
	store.SetWALMax(s, limit)
	most := writeUsage(t, s, path, 3*store.WALLook)
	stop()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	// What is written between two looks goes on top: 4 or 5 pages a write.
	if top := int64(limit + store.WALLook*5*4200); most > top {
		t.Errorf("the WAL grew to %d KB, want at most %d", most>>10, top>>10)
	}
}

// writeUsage writes n rows, and returns the largest size of the WAL.
func writeUsage(t *testing.T, s *store.SQL, path string, n int) (most int64) {
	t.Helper()
	for range n {
		if err := s.AppendUsage(t.Context(), store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "exec"}); err != nil {
			t.Fatal(err)
		}
		most = max(most, walSize(t, path))
	}
	return most
}

func walSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// A long read puts off the emptying of the WAL, and holds the writes back only
// for a moment. Without the read, the next look empties it.
func TestALongReadHardlyDelaysWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openWithSandbox(t, path)
	rows, err := store.Readers(s).QueryContext(t.Context(), "SELECT version FROM schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("nothing to read")
	}
	writeUsage(t, s, path, 300)
	had := walSize(t, path)
	store.SetWALMax(s, had*2/3) // past it, and less than twice
	start := time.Now()
	store.LookAtWAL(t.Context(), s)
	if took := time.Since(start); took > 2*time.Second { // it is 0.1 s; all of busy_timeout is 5 s
		t.Errorf("the writes waited %v for a read", took)
	}
	if now := walSize(t, path); now < had {
		t.Fatalf("the WAL went from %d to %d bytes under a read", had, now)
	}
	if ms, err := store.WriterWaits(t.Context(), s); err != nil || ms != 5000 {
		t.Errorf("busy_timeout = %d after it, %v", ms, err)
	}
	rows.Close()
	store.LookAtWAL(t.Context(), s)
	if now := walSize(t, path); now != 0 {
		t.Errorf("the WAL has %d bytes with nobody in it", now)
	}
}

// Whatever fails while the WAL is looked at, the writes after it wait for a
// busy database as long as ever.
func TestEmptyingTheWALLeavesTheTimeout(t *testing.T) {
	s, f, _ := openFaulty(t)
	store.SetWALMax(s, 4096)
	for step := 1; ; step++ {
		// A WAL of a few pages, for a wait that is far from the usual one.
		store.LookAtWAL(t.Context(), s)
		if err := s.SetSetting(t.Context(), "before", fmt.Sprint(step)); err != nil {
			t.Fatal(err)
		}
		f.arm(step, step, errDisk, nil)
		store.LookAtWAL(t.Context(), s)
		steps := f.disarm()
		if ms, err := store.WriterWaits(t.Context(), s); err != nil || ms != 5000 {
			t.Errorf("step %d failed: busy_timeout = %d, %v", step, ms, err)
		}
		if err := s.SetSetting(t.Context(), "after", fmt.Sprint(step)); err != nil {
			t.Errorf("step %d failed, then a write: %v", step, err)
		}
		if steps < step {
			if step != 7 {
				t.Errorf("%d steps, want 6: the look and its row, the short timeout, the emptying and its row, the long timeout", steps)
			}
			return
		}
	}
}

// Every way to write counts for the next look: a statement alone, one that
// returns a row, a transaction.
func TestEveryWriteCountsForTheWAL(t *testing.T) {
	s := openWithSandbox(t, filepath.Join(t.TempDir(), "s.db"))
	for name, write := range map[string]func() error{
		"statement":   func() error { return s.SetSetting(t.Context(), "a", "1") },
		"returning":   func() error { return s.AppendUsage(t.Context(), store.UsageEvent{SandboxID: "s1"}) },
		"transaction": func() error { return s.CreateSandbox(t.Context(), store.Sandbox{ID: "s2", OwnerID: "o1"}) },
	} {
		before := store.WritesSeen(s)
		if err := write(); err != nil {
			t.Fatal(err)
		}
		if n := store.WritesSeen(s) - before; n != 1 {
			t.Errorf("%s: counted %d times", name, n)
		}
	}
}

// A statement that writes and got to the readers by mistake is refused, on
// every one of them: all the tests of the SQLite store check that none does.
func TestReadersCannotWrite(t *testing.T) {
	s := openWithSandbox(t, filepath.Join(t.TempDir(), "s.db"))
	db := store.Readers(s)
	n := db.Stats().MaxOpenConnections
	if n < 2 {
		t.Fatalf("%d connections for reads", n)
	}
	for i := range n {
		conn, err := db.Conn(t.Context()) // held, so that the next one is another
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for _, q := range []string{
			"INSERT INTO settings (key, value) VALUES ('a', '1')",
			"UPDATE sandboxes SET name = 'x' RETURNING name",
			"DELETE FROM api_keys",
			"CREATE TABLE t (x)",
			"DROP TABLE api_keys",
		} {
			rows, err := conn.QueryContext(t.Context(), q)
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				rows.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "readonly") {
				t.Errorf("connection %d, %s: %v", i, q, err)
			}
		}
	}
}

// Once a write has returned, every read sees it, whoever asks and whatever
// else is read at the time: a key or a token that was revoked opens nothing.
func TestReadersSeeWhatWasWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openWithSandbox(t, path)
	other, err := store.OpenSQLite(path) // another process, for SQLite
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	ctx, stop := context.WithCancel(t.Context())
	var busy sync.WaitGroup
	for range 3 { // reads that begin before the write and end after it
		inBackground(&busy, func() {
			for ctx.Err() == nil {
				s.ListSandboxes(ctx, "o1")
				s.LookupAPIKey(ctx, "h1")
			}
		})
	}
	defer busy.Wait()
	defer stop()
	everybody := func(what string, read func(*store.SQL) error) {
		t.Helper()
		var all sync.WaitGroup
		for i := range 12 {
			inBackground(&all, func() {
				if err := read([]*store.SQL{s, other}[i%2]); err != nil {
					t.Errorf("%s: %v", what, err)
				}
			})
		}
		all.Wait()
	}
	gone := func(err error) error {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("err = %v, want not found", err)
	}
	now := time.Now().UTC()
	for i := range 50 {
		id := fmt.Sprint("n", i)
		if err := errors.Join(
			s.CreateAPIKey(ctx, store.APIKey{ID: id, OwnerID: "o1", Hash: id}),
			s.CreateAdminToken(ctx, store.AdminToken{ID: id, Hash: id}),
		); err != nil {
			t.Fatal(err)
		}
		everybody("a new key", func(s *store.SQL) error { return second(s.LookupAPIKey(ctx, id)) })
		everybody("a new admin token", func(s *store.SQL) error { return second(s.LookupAdminToken(ctx, id, now)) })
		if err := s.RevokeAPIKey(ctx, id, now); err != nil {
			t.Fatal(err)
		}
		everybody("a revoked key", func(s *store.SQL) error { return gone(second(s.LookupAPIKey(ctx, id))) })
		if err := s.RevokeAdminToken(ctx, id, now); err != nil {
			t.Fatal(err)
		}
		everybody("a revoked admin token", func(s *store.SQL) error { return gone(second(s.LookupAdminToken(ctx, id, now))) })
	}
}

// noWALDriver is SQLite on a file system where connections can't share memory:
// it has no WAL there, and a read and a write lock each other out.
type noWALDriver struct{ driver.Driver }

func (d noWALDriver) Open(name string) (driver.Conn, error) {
	return d.Driver.Open(name + "&vfs=unix-dotfile")
}

func init() {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	sql.Register("sqlite-no-wal", noWALDriver{db.Driver()})
}

// Without a WAL there is one connection for everything, as there always was.
func TestReadersNeedAWAL(t *testing.T) {
	for name, open := range map[string]func() (*store.SQL, error){
		"memory": func() (*store.SQL, error) { return store.OpenSQLite(":memory:") },
		"no shared memory": func() (*store.SQL, error) {
			return store.OpenSQLiteWith("sqlite-no-wal", filepath.Join(t.TempDir(), "s.db"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := open()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if store.Readers(s) != nil {
				t.Fatal("it has connections for reads")
			}
			var all sync.WaitGroup
			for i := range 8 {
				inBackground(&all, func() {
					id := fmt.Sprint("s", i)
					if err := s.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "o1"}); err != nil {
						t.Error(err)
					}
					if _, err := s.GetSandbox(t.Context(), id); err != nil {
						t.Error(err)
					}
				})
			}
			all.Wait()
		})
	}
}

// A closed store leaves one file, with everything in it.
func TestCloseLeavesNoWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openWithSandbox(t, path)
	var all sync.WaitGroup
	for range 8 {
		inBackground(&all, func() {
			if _, err := s.ListSandboxes(t.Context(), ""); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, end := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + end); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after the close: %v", end, err)
		}
	}
}

package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// watched is the SQLite driver that tells what the connection that writes does.
type watchedDriver struct{ driver.Driver }

type watchedConn struct {
	driver.Conn
	w *watch
}

type watch struct {
	begun     atomic.Int64
	open      atomic.Bool  // a transaction is
	plain     atomic.Int64 // statements outside one
	commits   atomic.Int64 // tried since together let the writes go: the first is its own
	atCommit  func()       // before a COMMIT, if set
	commitErr error        // of a COMMIT that does nothing, if set
}

var watches sync.Map

func init() {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	sql.Register("sqlite-watched", watchedDriver{db.Driver()})
}

func (d watchedDriver) Open(name string) (driver.Conn, error) {
	c, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	path, _, _ := strings.Cut(strings.TrimPrefix(name, "file:"), "?")
	w, _ := watches.Load(path)
	return &watchedConn{c, w.(*watch)}, nil
}

func (c *watchedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if !c.w.open.Load() {
		c.w.plain.Add(1)
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *watchedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c *watchedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.w.begun.Add(1)
	c.w.open.Store(true)
	return watchedTx{tx, c.w}, nil
}

type watchedTx struct {
	driver.Tx
	w *watch
}

func (t watchedTx) Commit() error {
	t.w.commits.Add(1)
	defer t.w.open.Store(false)
	if t.w.atCommit != nil {
		t.w.atCommit()
	}
	if t.w.commitErr != nil {
		t.Tx.Rollback()
		return t.w.commitErr
	}
	return t.Tx.Commit()
}

func (t watchedTx) Rollback() error {
	defer t.w.open.Store(false)
	return t.Tx.Rollback()
}

// line is a store whose writers can be made to wait in line, a connection that
// sees only what is committed, and the table t, with a unique id.
type line struct {
	*testing.T
	s     *store.SQL
	w     *watch
	path  string
	other *sql.DB
}

func newLine(t *testing.T) *line {
	path := filepath.Join(t.TempDir(), "s.db")
	l := &line{T: t, w: &watch{}, path: path}
	watches.Store(path, l.w)
	var err error
	if l.s, err = store.OpenSQLiteWith("sqlite-watched", path); err != nil {
		t.Fatal(err)
	}
	if l.other, err = sql.Open("sqlite", store.NewSQLiteDSN(path)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.other.Close(); l.s.Close(); watches.Delete(path) })
	store.ShareFor(l.s, time.Minute) // the tests count transactions, on a busy machine too
	if err := l.write(t.Context(), "CREATE TABLE t (id TEXT PRIMARY KEY, n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *line) write(ctx context.Context, q string, args ...any) error {
	return store.Write(ctx, l.s, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q, args...); return err })
}

func (l *line) add(id string) error { return l.write(l.Context(), "INSERT INTO t VALUES (?, 1)", id) }

// together starts fns while another write is under way, each once the one
// before it waits, and then lets them go. It returns their errors and how many
// transactions they took.
func (l *line) together(fns ...func() error) ([]error, int64) {
	l.Helper()
	first, go_ := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	inBackground(&wg, func() {
		store.Write(context.Background(), l.s, func(*sql.Tx) error { close(first); <-go_; return nil })
	})
	<-first
	errs := make([]error, len(fns))
	for i, fn := range fns {
		inBackground(&wg, func() { errs[i] = fn() })
		l.waiting(i + 1)
	}
	before := l.w.begun.Load()
	l.w.commits.Store(0)
	close(go_)
	wg.Wait()
	return errs, l.w.begun.Load() - before
}

// waiting returns once n writes are in line.
func (l *line) waiting(n int) {
	l.Helper()
	for end := time.Now().Add(10 * time.Second); store.Waiting(l.s) < n; time.Sleep(100 * time.Microsecond) {
		if time.Now().After(end) {
			l.Fatalf("%d writes in line, want %d", store.Waiting(l.s), n)
		}
	}
}

// has is the ids that another connection finds.
func (l *line) has() []string {
	l.Helper()
	ids, err := queryAll(l.other, "SELECT id FROM t ORDER BY id")
	if err != nil {
		l.Fatal(err)
	}
	return ids
}

func (l *line) wantIDs(want ...string) {
	l.Helper()
	if got := l.has(); fmt.Sprint(got) != fmt.Sprint(want) {
		l.Errorf("stored %v, want %v", got, want)
	}
}

// Those who wait while one writes share the next transaction, sharedMax at most.
func TestWritersShareACommit(t *testing.T) {
	l := newLine(t)
	var fns []func() error
	for i := range store.SharedMax + 6 {
		fns = append(fns, func() error { return l.add(fmt.Sprint(i)) })
	}
	errs, n := l.together(fns...)
	if err := errors.Join(errs...); err != nil || n != 2 {
		t.Errorf("%d writes took %d transactions, want 2: %v", len(fns), n, err)
	}
	if got := len(l.has()); got != len(fns) {
		t.Errorf("%d rows of %d", got, len(fns))
	}
}

// Nobody is told anything, not even that theirs failed, before the commit that
// it depends on has returned.
func TestNobodyHearsBeforeTheCommit(t *testing.T) {
	l := newLine(t)
	var told atomic.Int64
	var early atomic.Int64
	tell := func(fn func() error) func() error {
		return func() error { err := fn(); told.Add(1); return err }
	}
	l.w.atCommit = func() {
		time.Sleep(20 * time.Millisecond) // whoever was told by now has the time to say so
		early.Add(told.Load())
	}
	errs, n := l.together(
		tell(func() error { return l.add("a") }),
		tell(func() error { return l.add("a") }), // refused because of the first
		tell(func() error { return l.add("b") }),
	)
	if n != 1 || early.Load() != 0 {
		t.Errorf("%d transactions, %d told before a commit", n, early.Load())
	}
	if errs[0] != nil || errs[1] == nil || errs[2] != nil {
		t.Errorf("%v", errs)
	}
	l.wantIDs("a", "b")
}

// A commit that fails fails for all, with that error: the one that was refused
// because of a row that is now gone must not hear that the row is there.
func TestAFailedCommitFailsForAll(t *testing.T) {
	l := newLine(t)
	disk := errors.New("disk I/O error")
	l.w.atCommit = func() {
		if l.w.commits.Load() > 1 { // not the one that makes them wait
			l.w.commitErr = disk
		}
	}
	errs, _ := l.together(
		func() error { return l.add("a") },
		func() error { return l.add("a") },
		func() error { return l.add("b") },
	)
	for i, err := range errs {
		if !errors.Is(err, disk) || strings.Contains(err.Error(), "UNIQUE") {
			t.Errorf("write %d: %v, want the error of the commit", i, err)
		}
	}
	l.w.atCommit, l.w.commitErr = nil, nil
	l.wantIDs()
	if err := l.add("c"); err != nil {
		t.Error(err)
	}
	l.wantIDs("c")
}

// A commit has flushed the WAL when it returns: synchronous is FULL.
func TestACommitIsAFlush(t *testing.T) {
	l := newLine(t)
	if n, err := store.WriterSynchronous(t.Context(), l.s); err != nil || n != 2 {
		t.Errorf("synchronous = %d, %v; want 2, FULL", n, err)
	}
}

// A commit that finds the database busy has stored nothing: each is done again.
func TestABusyCommitIsDoneAgain(t *testing.T) {
	l := newLine(t)
	l.w.atCommit = func() {
		l.w.commitErr = nil
		if l.w.commits.Load() == 2 { // the first that is shared
			l.w.commitErr = errBusy
		}
	}
	errs, n := l.together(
		func() error { return l.add("a") },
		func() error { return l.add("a") },
		func() error { return l.add("b") },
	)
	if errs[0] != nil || errs[1] == nil || errs[2] != nil || n != 4 {
		t.Errorf("%v in %d transactions, want 4", errs, n)
	}
	l.wantIDs("a", "b")
}

// Whatever happens to one of them, the others are stored, each once.
func TestOneOfThemFails(t *testing.T) {
	own := errors.New("changed my mind")
	slow := "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 100000000) INSERT INTO t SELECT 'slow'||x, 1 FROM c"
	for name, tc := range map[string]struct {
		do  func(l *line) error
		ok  func(error) bool
		txs int64 // how many transactions all of it takes, 0 when that depends on the time
	}{
		"refused by a constraint": {
			do:  func(l *line) error { return l.add("a") },
			ok:  func(err error) bool { return err != nil && strings.Contains(err.Error(), "UNIQUE") },
			txs: 1,
		},
		"undone by its caller": {
			do: func(l *line) error {
				return store.Write(t.Context(), l.s, func(tx *sql.Tx) error {
					tx.Exec("INSERT INTO t VALUES ('mine', 1)")
					tx.Exec("DELETE FROM t WHERE id = 'a'")
					return own
				})
			},
			ok:  func(err error) bool { return errors.Is(err, own) },
			txs: 1,
		},
		"panics": {
			do: func(l *line) (err error) {
				defer func() { err = fmt.Errorf("%v", recover()) }()
				return store.Write(t.Context(), l.s, func(tx *sql.Tx) error {
					tx.Exec("INSERT INTO t VALUES ('mine', 1)")
					panic("oh")
				})
			},
			ok:  func(err error) bool { return err.Error() == "oh" },
			txs: 1,
		},
		// SQLite undoes the whole transaction when a statement that writes is
		// interrupted: the three are done again, each alone.
		"interrupted": {
			do: func(l *line) error {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				return store.Write(ctx, l.s, func(tx *sql.Tx) error {
					time.AfterFunc(20*time.Millisecond, cancel)
					_, err := tx.ExecContext(ctx, slow)
					return err
				})
			},
			ok:  func(err error) bool { return errors.Is(err, context.Canceled) },
			txs: 3, // the shared one, and a and b; the third doesn't begin again
		},
		// So it does after some errors of the disk.
		"loses the transaction": {
			do: func(l *line) error {
				return store.Write(t.Context(), l.s, func(tx *sql.Tx) error {
					tx.Exec("INSERT INTO t VALUES ('mine', 1)")
					tx.Exec("ROLLBACK")
					return own
				})
			},
			ok:  func(err error) bool { return errors.Is(err, own) },
			txs: 4,
		},
		"fills the disk": {
			do: func(l *line) error {
				return store.Write(t.Context(), l.s, func(tx *sql.Tx) error {
					if _, err := tx.Exec("PRAGMA max_page_count = 200"); err != nil {
						return err
					}
					_, err := tx.Exec(slow)
					return err
				})
			},
			ok: func(err error) bool { return err != nil && strings.Contains(err.Error(), "full") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLine(t)
			errs, n := l.together(
				func() error { return l.add("a") },
				func() error { return tc.do(l) },
				func() error { return l.add("b") },
			)
			if errs[0] != nil || errs[2] != nil {
				t.Errorf("the others: %v, %v", errs[0], errs[2])
			}
			if !tc.ok(errs[1]) {
				t.Errorf("the one that fails: %v", errs[1])
			}
			if tc.txs > 0 && n != tc.txs {
				t.Errorf("%d transactions, want %d", n, tc.txs)
			}
			l.wantIDs("a", "b")
			if err := l.add("c"); err != nil {
				t.Errorf("a write after it: %v", err)
			}
		})
	}
}

// A panic alone gives the one connection back too.
func TestAPanicAloneLetsTheOthersWrite(t *testing.T) {
	l := newLine(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic is lost")
			}
		}()
		store.Write(t.Context(), l.s, func(*sql.Tx) error { panic("oh") })
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := l.write(ctx, "INSERT INTO t VALUES ('a', 1)"); err != nil {
		t.Error(err)
	}
}

// Whoever gives up in the line is not written, and hears it at once.
func TestGivingUpInTheLine(t *testing.T) {
	l := newLine(t)
	ctx, cancel := context.WithCancel(t.Context())
	gone := make(chan error, 1)
	var ran atomic.Bool
	errs, _ := l.together(
		func() error { return l.add("a") },
		func() error {
			gone <- store.Write(ctx, l.s, func(*sql.Tx) error { ran.Store(true); return nil })
			return nil
		},
		func() error {
			cancel()
			if err := <-gone; !errors.Is(err, context.Canceled) { // while the first write still runs
				return fmt.Errorf("gave up: %v", err)
			}
			return l.add("b")
		},
	)
	if err := errors.Join(errs...); err != nil || ran.Load() {
		t.Errorf("done all the same: %v; %v", ran.Load(), err)
	}
	l.wantIDs("a", "b")
}

// The transaction is nobody's own: the first in it gives up after its part, and
// it goes on for the others, and for that one too.
func TestTheFirstOfThemGivesUp(t *testing.T) {
	l := newLine(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errs, n := l.together(
		func() error {
			return store.Write(ctx, l.s, func(tx *sql.Tx) error {
				_, err := tx.Exec("INSERT INTO t VALUES ('a', 1)")
				cancel()
				time.Sleep(5 * time.Millisecond) // time for a transaction of ctx to end
				return err
			})
		},
		func() error { return l.add("b") },
	)
	if err := errors.Join(errs...); err != nil || n != 1 {
		t.Errorf("%d transactions, want 1: %v", n, err)
	}
	l.wantIDs("a", "b")
}

// A statement that is known to be long shares with nobody, and nobody waits
// long for others that turn out to be slow.
func TestLongWritesDoNotTakeOthersAlong(t *testing.T) {
	l := newLine(t)
	before := l.w.plain.Load()
	errs, n := l.together(
		func() error { return l.add("a") },
		func() error { return l.add("b") },
		func() error { return store.WriteLong(t.Context(), l.s, "DELETE FROM t WHERE id = 'none'") },
		func() error { return l.add("c") },
		func() error { return l.add("d") },
	)
	if err := errors.Join(errs...); err != nil || n != 2 || l.w.plain.Load() != before+1 { // the long one is a statement by itself
		t.Errorf("%d transactions and %d statements alone, want 2 and 1: %v", n, l.w.plain.Load()-before, err)
	}
	store.ShareFor(l.s, 0)
	slow := func() error {
		return store.Write(t.Context(), l.s, func(*sql.Tx) error { time.Sleep(30 * time.Millisecond); return nil })
	}
	if errs, n = l.together(slow, slow, slow); errors.Join(errs...) != nil || n != 3 {
		t.Errorf("three slow ones: %d transactions, want 3: %v", n, errs)
	}
	l.wantIDs("a", "b", "c", "d")
}

// Another process has the database: those in line get it after it, each once,
// and one that gives up doesn't wait for it.
func TestAnotherProcessHoldsTheDatabase(t *testing.T) {
	l := newLine(t)
	conn, err := l.other.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	inBackground(&wg, func() { errs[0] = l.add("a") })
	for !store.Working(l.s) {
		time.Sleep(100 * time.Microsecond)
	}
	ctx, cancel := context.WithCancel(t.Context())
	gone := make(chan error, 1)
	go func() { gone <- l.write(ctx, "INSERT INTO t VALUES ('gone', 1)") }()
	l.waiting(1)
	for i, id := range []string{"b", "c", "d"} {
		inBackground(&wg, func() { errs[i+1] = l.add(id) })
		l.waiting(i + 2)
	}
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Errorf("gave up: %v", err)
	}
	if _, err := conn.ExecContext(t.Context(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Error(err)
	}
	l.wantIDs("a", "b", "c", "d")
}

// A key that is revoked along with other writes is refused, here and by another
// process, from the moment its caller hears of it.
func TestRevokedInASharedTransaction(t *testing.T) {
	l := newLine(t)
	elsewhere, err := store.OpenSQLite(l.path)
	if err != nil {
		t.Fatal(err)
	}
	defer elsewhere.Close()
	var fns []func() error
	for i := range 10 {
		key := fmt.Sprint("k", i)
		if err := l.s.CreateAPIKey(t.Context(), store.APIKey{ID: key, OwnerID: "o", Hash: key}); err != nil {
			t.Fatal(err)
		}
		fns = append(fns, func() error { return l.add(key) }, func() error {
			if err := l.s.RevokeAPIKey(t.Context(), key, time.Now()); err != nil {
				return err
			}
			for _, s := range []*store.SQL{l.s, elsewhere} {
				if _, err := s.LookupAPIKey(t.Context(), key); !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("%s after it was revoked: %v", key, err)
				}
			}
			return nil
		})
	}
	if errs, n := l.together(fns...); errors.Join(errs...) != nil || n != 1 {
		t.Errorf("%d transactions, want 1: %v", n, errors.Join(errs...))
	}
}

// What is decided inside a transaction holds for those that share one: a limit
// is not passed, and a value changes hands once.
func TestDecisionsInASharedTransaction(t *testing.T) {
	l := newLine(t)
	ctx := t.Context()
	if err := l.s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	if err := l.s.SetSetting(ctx, "a", "0"); err != nil {
		t.Fatal(err)
	}
	var fns []func() error
	var swapped, first, allowed atomic.Int64
	for i := range 20 {
		fns = append(fns,
			func() error {
				return l.s.CreateSandboxWithQuota(ctx, store.Sandbox{ID: fmt.Sprint("s", i), OwnerID: "o", TemplateID: "base", State: "running"}, store.Quota{Owner: 5})
			},
			func() error {
				ok, err := l.s.SwapSetting(ctx, "a", "0", fmt.Sprint("new", i))
				if ok {
					swapped.Add(1)
				}
				return err
			},
			func() error {
				at := time.Now().Add(time.Hour)
				_, ok, err := l.s.BeginCall(ctx, store.IdempotentCall{ID: "c", Token: fmt.Sprint(i), LockedUntil: at, ExpiresAt: at}, time.Now())
				if ok {
					first.Add(1)
				}
				return err
			},
			func() error {
				ok, _, err := l.s.AllowRate(ctx, "k", time.Unix(1_800_000_000, 0), 60, 7)
				if ok {
					allowed.Add(1)
				}
				return err
			})
	}
	errs, _ := l.together(fns[:store.SharedMax]...)
	made := 0
	for i, err := range errs {
		switch {
		case i%4 == 0 && err == nil:
			made++
		case i%4 == 0 && errors.As(err, new(*store.QuotaError)):
		case err != nil:
			t.Errorf("write %d: %v", i, err)
		}
	}
	if made != 5 || swapped.Load() != 1 || first.Load() != 1 || allowed.Load() != 7 {
		t.Errorf("%d sandboxes of 5, %d swaps of 1, %d first calls of 1, %d allowed of 7", made, swapped.Load(), first.Load(), allowed.Load())
	}
	live, err := l.s.ListSandboxes(ctx, "o")
	if err != nil || len(live) != 5 {
		t.Errorf("%d sandboxes: %v", len(live), err)
	}
}

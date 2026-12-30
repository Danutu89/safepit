//go:build unix

package store_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

const (
	otherDB   = "SAFEPIT_TEST_OTHER_DB"
	otherDoes = "SAFEPIT_TEST_OTHER_DOES"
)

// otherProcess is what the process of startOther does. It says when it is at it.
func otherProcess(path, does string) error {
	ctx := context.Background()
	if does == "turn" {
		if !store.HoldTurn(path) {
			return errors.New("no turn")
		}
		fmt.Println("in")
		time.Sleep(time.Hour)
	}
	s, err := store.OpenSQLite(path)
	if err != nil {
		return err
	}
	switch does {
	case "open":
		fmt.Println("in")
		return s.Close()
	case "transaction":
		return store.Write(ctx, s, func(tx *sql.Tx) error {
			fmt.Println("in")
			time.Sleep(time.Hour)
			return nil
		})
	}
	failed := make(chan error)
	for range 8 { // "write"
		go func() {
			for {
				if err := s.UpsertTemplate(ctx, store.Template{ID: "busy", Name: "busy"}); err != nil {
					failed <- err
				}
			}
		}()
	}
	fmt.Println("in")
	return <-failed
}

type other struct {
	*exec.Cmd
	in chan bool // it said so, or it ended without
}

func startOther(t *testing.T, path, does string) other {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), otherDB+"="+path, otherDoes+"="+does)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	o := other{cmd, make(chan bool, 1)}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	go func() { o.in <- bufio.NewScanner(out).Scan() }()
	return o
}

func (o other) isIn(t *testing.T) {
	t.Helper()
	select {
	case ok := <-o.in:
		if !ok {
			t.Fatal("the other process ended")
		}
	case <-time.After(time.Minute):
		t.Fatal("the other process doesn't start")
	}
}

func openAt(t *testing.T, path string) *store.SQL {
	t.Helper()
	s, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func writeOne(t *testing.T, s *store.SQL) time.Duration {
	t.Helper()
	at := time.Now()
	if err := s.UpsertTemplate(t.Context(), store.Template{ID: "mine", Name: "mine"}); err != nil {
		t.Fatal(err)
	}
	return time.Since(at)
}

// A server that writes without a pause used to keep an sp command, or a second
// gateway, waiting for seconds.
func TestTwoProcessesTakeTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openAt(t, path)
	startOther(t, path, "write").isIn(t)
	var longest, all time.Duration
	const writes = 30
	for i := range writes {
		d := writeOne(t, s)
		longest, all = max(longest, d), all+d
		if all > 10*time.Second { // about 1 s on a loaded machine, and 15 s or more without turns
			t.Fatalf("%d of %d writes waited %v, the longest %v", i+1, writes, all, longest)
		}
		time.Sleep(5 * time.Millisecond) // as commands come: not one after the other
	}
	t.Logf("%d writes waited %v, the longest %v", writes, all, longest)
}

// Who holds a turn and is killed holds nobody up: the kernel gives it back.
func TestKilledInItsTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openAt(t, path)
	o := startOther(t, path, "transaction")
	o.isIn(t)
	o.Process.Kill()
	o.Wait()
	if d := writeOne(t, s); d > 800*time.Millisecond {
		t.Errorf("the next write waited %v", d)
	}
	if !store.HasTurns(s) {
		t.Error("it wrote without a turn")
	}
}

// One that is stopped in its turn costs the others one long wait, not one for
// each write, and once it goes on they take turns again.
func TestStoppedInItsTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openAt(t, path)
	o := startOther(t, path, "turn")
	o.isIn(t)
	if err := o.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	var all time.Duration
	const writes = 60
	for range writes {
		all += writeOne(t, s)
	}
	if all < 900*time.Millisecond || all > writes*time.Second/2 {
		t.Errorf("%d writes waited %v, want about a second", writes, all)
	}
	if store.HasTurns(s) {
		t.Error("the writes had turns beside the stopped process")
	}
	o.Process.Kill() // stopped as it is
	o.Wait()
	writeOne(t, s)
	if !store.HasTurns(s) {
		t.Error("no turn after the stopped process is gone")
	}
}

// Whoever has written for a while gets past nobody who waits.
func TestWhoWaitsIsNext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	openAt(t, path)
	busy, waits := store.OpenTurn(path), store.OpenTurn(path)
	defer busy.Close()
	defer waits.Close()
	for range 20 {
		end := busy.Take()
		got := make(chan func())
		go func() { got <- waits.Take() }()
		waits.InLine(t.Context())
		busy.Old()
		end()
		again := make(chan func())
		go func() { again <- busy.Take() }()
		select {
		case <-again:
			t.Fatal("it wrote again before the one that waited")
		case end = <-got:
		}
		end()
		(<-again)()
	}
}

// What cannot be locked is done without: the store works as before.
func TestWithoutTurns(t *testing.T) {
	for _, end := range []string{"-next", "-turn"} {
		path := filepath.Join(t.TempDir(), "s.db")
		if err := os.Mkdir(path+end, 0o700); err != nil {
			t.Fatal(err)
		}
		s := openAt(t, path)
		writeOne(t, s)
		if store.HasTurns(s) {
			t.Errorf("turns with a directory as %s", end)
		}
	}
}

// sp ls, sp doctor and the like only read: they must not wait for the one that
// writes, not even while they open the file.
func TestOpeningWaitsForNoWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s := openAt(t, path)
	err := store.Write(t.Context(), s, func(*sql.Tx) error {
		o := startOther(t, path, "open")
		select {
		case ok := <-o.in:
			if !ok {
				t.Error("it could not be opened")
			}
		case <-time.After(20 * time.Second):
			t.Error("it still waits for a write of another process")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Two that find an old schema at the same moment: one changes it, and the other
// sees that when its turn comes.
func TestMigratedOnceByTwoProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	first, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	do := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	do("BEGIN IMMEDIATE")
	dropPolicies(t, db)
	do("COMMIT")
	do("BEGIN IMMEDIATE") // both look at the schema before either can change it
	a, b := startOther(t, path, "open"), startOther(t, path, "open")
	time.Sleep(time.Second) // one that comes later finds nothing to do, which is fine too
	do("COMMIT")
	a.isIn(t)
	b.isIn(t)
	var n, newest int
	if err := db.QueryRow("SELECT COUNT(*), MAX(version) FROM schema_migrations").Scan(&n, &newest); err != nil || n != newest || n < 33 {
		t.Fatalf("%d migrations, the newest %d, %v", n, newest, err)
	}
}

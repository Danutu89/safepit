package store_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

const crashDB = "SAFEPIT_TEST_CRASH_DB"

// TestMain also is the process that TestKilledWhileWriting kills, and the other
// one of turns_test.go.
func TestMain(m *testing.M) {
	if path := os.Getenv(otherDB); path != "" {
		if err := otherProcess(path, os.Getenv(otherDoes)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if path := os.Getenv(crashDB); path != "" {
		if err := writeUntilKilled(path); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
}

var errHalfDone = errors.New("half done")

// writeUntilKilled writes from 32 goroutines and prints what it was told is
// stored. A write is a row in each of two tables; every fourth gives up between
// them.
func writeUntilKilled(path string) error {
	ctx := context.Background()
	s, err := store.OpenSQLite(path)
	if err != nil {
		return err
	}
	if err := store.Write(ctx, s, func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TABLE IF NOT EXISTS a (id TEXT PRIMARY KEY); CREATE TABLE IF NOT EXISTS b (id TEXT PRIMARY KEY)")
		return err
	}); err != nil {
		return err
	}
	failed := make(chan error)
	for w := range 32 {
		go func() {
			for i := 0; ; i++ {
				id := fmt.Sprintf("%d-%d-%d", os.Getpid(), w, i)
				err := store.Write(ctx, s, func(tx *sql.Tx) error {
					if _, err := tx.Exec("INSERT INTO a VALUES (?)", id); err != nil {
						return err
					}
					if i%4 == 3 {
						return errHalfDone
					}
					_, err := tx.Exec("INSERT INTO b VALUES (?)", id)
					return err
				})
				if err == nil {
					_, err = fmt.Printf("%s\n", id)
				}
				if err != nil && !errors.Is(err, errHalfDone) {
					failed <- err
				}
			}
		}()
	}
	return <-failed
}

// A process that is killed while 32 callers write has lost nothing it said was
// stored, and has left no half of a transaction.
func TestKilledWhileWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	told := map[string]bool{}
	for range 4 { // each goes on with what the one before it left
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), crashDB+"="+path)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		kill := sync.OnceFunc(func() { cmd.Process.Kill() })
		defer kill()
		n := len(told)
		for r := bufio.NewReader(out); ; {
			id, err := r.ReadString('\n')
			if err != nil {
				break // what it was printing when it died
			}
			if len(told) == n {
				time.AfterFunc(time.Duration(rand.Int64N(int64(80*time.Millisecond))), kill)
			}
			told[strings.TrimSpace(id)] = true
		}
		cmd.Wait()
		if stderr.Len() > 0 || len(told) == n {
			t.Fatalf("it wrote %d: %s", len(told)-n, stderr.String())
		}
		checkCrashed(t, path, told)
	}
	t.Logf("%d writes were told to be stored", len(told))
}

func checkCrashed(t *testing.T, path string, told map[string]bool) {
	t.Helper()
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if ok, err := queryAll(db, "PRAGMA integrity_check"); err != nil || len(ok) != 1 || !strings.Contains(ok[0], "ok") {
		t.Fatalf("integrity_check: %v, %v", ok, err)
	}
	var a, b int
	if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM a WHERE id NOT IN (SELECT id FROM b)), (SELECT COUNT(*) FROM b WHERE id NOT IN (SELECT id FROM a))").Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	if a+b > 0 {
		t.Errorf("%d and %d halves of transactions", a, b)
	}
	for id := range told {
		var one int
		if err := db.QueryRow("SELECT 1 FROM a WHERE id = ?", id).Scan(&one); err != nil {
			t.Fatalf("%s was told to be stored: %v", id, err)
		}
	}
}

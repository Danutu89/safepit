package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// The space of what PruneHistory deleted is used again: a database that forgets
// as much as it learns stops growing. The file does not shrink.
func TestSQLiteReusesPrunedSpace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	pages := func(pragma string) (n int) {
		t.Helper()
		if err := raw.QueryRow("PRAGMA " + pragma).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ctx := context.Background()
	owner := strings.Repeat("o", 200)
	base := time.Now().Add(-1000 * time.Hour)
	day := func(d int) {
		t.Helper()
		tx, err := raw.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3000 {
			if _, err := tx.Exec("INSERT INTO usage_events (sandbox_id, owner_id, kind, quantity, at) VALUES (?, ?, 'exec', 1, ?)",
				fmt.Sprintf("sb-%d-%d", d, i), owner, base.Add(time.Duration(d)*24*time.Hour).UnixNano()); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	day(0)
	day(1)
	full := pages("page_count")
	for d := 2; d < 8; d++ {
		if _, err := st.PruneHistory(ctx, base.Add(time.Duration(d-1)*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if d == 2 && pages("freelist_count") < full/4 {
			t.Fatalf("%d pages of %d are free after half of the events went", pages("freelist_count"), full)
		}
		day(d)
	}
	if got := pages("page_count"); got > full+full/4 {
		t.Errorf("the file grew from %d to %d pages in 6 days that each replaced one", full, got)
	}
}

// A request in the middle of a long prune does not wait for its end.
func TestPruneHistoryLetsOthersIn(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	old := time.Now().Add(-48 * time.Hour)
	for range 2500 {
		if err := st.AppendUsage(ctx, store.UsageEvent{SandboxID: "s", OwnerID: "o", Kind: "exec", At: old}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.PruneHistory(ctx, time.Now().Add(-24*time.Hour))
		done <- err
	}()
	between := false
	for {
		left, err := st.ListUsage(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		between = between || len(left) > 0 && len(left) < 2500
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if !between {
				t.Error("nobody got to the database before the prune had ended")
			}
			return
		default:
		}
	}
}

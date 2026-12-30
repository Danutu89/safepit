package store_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func hibernated(t *testing.T, st store.Store, n int) (bytes func(round int) map[string]int64) {
	t.Helper()
	ctx, now := t.Context(), time.Now().UTC()
	if err := st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"n1", "n2"} {
		if err := st.UpsertNode(ctx, store.Node{ID: id, Runtime: "local", TokenHash: "h" + id, LastHeartbeat: now, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	end := now.Add(time.Hour)
	for i := n - 1; i >= 0; i-- { // in the table the other way around
		if err := st.CreateSandbox(ctx, store.Sandbox{ID: fmt.Sprintf("sb_%04d", i), OwnerID: "o", TemplateID: "base", NodeID: "n1", Runtime: "local",
			State: "hibernated", CreatedAt: now.Add(-time.Duration(i) * time.Second), ExpiresAt: &end}); err != nil {
			t.Fatal(err)
		}
	}
	return func(round int) map[string]int64 {
		m := map[string]int64{}
		for i := range n {
			m[fmt.Sprintf("sb_%04d", i)] = int64(round*1000 + i)
		}
		return m
	}
}

func wantStored(t *testing.T, st store.Store, want map[string]int64) {
	t.Helper()
	list, err := st.ListSandboxes(t.Context(), "o")
	if err != nil {
		t.Fatal(err)
	}
	for _, sb := range list {
		if sb.StoredBytes != want[sb.ID] {
			t.Fatalf("%s takes %d, want %d", sb.ID, sb.StoredBytes, want[sb.ID])
		}
	}
}

// A heartbeat of a node that hibernated all it has says what each takes. The
// node gives up after 15 s, and the usage it counted is only taken after that.
func TestStoredBytesBudget(t *testing.T) {
	st, err := store.OpenSQLiteWith("sqlite-counting", filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	bytes := hibernated(t, st, 1000)
	before := dbNow()
	if err := st.SetStoredBytes(t.Context(), "n1", bytes(1)); err != nil {
		t.Fatal(err)
	}
	if got := dbNow().sub(before); got.statements > 11 || got.writes > 10 {
		t.Errorf("1,000 changed at once cost %+v, more than 11 statements and 10 writes", got)
	}
	wantStored(t, st, bytes(1))
}

// Whoever else changes many sandboxes at once takes their rows in an order of
// its own. Postgres must not have to end one of the two with an error, and what
// the node said is there in the end.
func TestPostgresStoredBytesDontDeadlock(t *testing.T) {
	dsn := postgresSchema(t)
	st, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	bytes := hibernated(t, st, 200)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	during := func(what func(i int) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := what(i); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	during(func(int) error {
		if _, err := st.SuspendOwner(ctx, "o", "x", time.Now()); err != nil {
			return err
		}
		_, err := st.ResumeOwner(ctx, "o", time.Now())
		return err
	})
	during(func(i int) error { return st.SetStoredBytes(ctx, "n1", bytes(-i)) }) // the same node on another replica
	during(func(i int) error { return st.SetStoredBytes(ctx, "n2", bytes(i)) })
	for r := range 15 {
		if err := st.SetStoredBytes(ctx, "n1", bytes(r)); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()

	// One that somebody holds is written when it is free, the others before.
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE sandboxes SET name = 'x' WHERE id = 'sb_0050'"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- st.SetStoredBytes(ctx, "n1", bytes(77)) }()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		first, err := st.GetSandbox(ctx, "sb_0000")
		if err != nil {
			t.Fatal(err)
		}
		if first.StoredBytes == 77_000 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("all of them wait for one that somebody holds")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("it did not wait for the one that somebody holds: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantStored(t, st, bytes(77))
}

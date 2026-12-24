package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

func legacyState(t *testing.T, dir string) (path string) {
	t.Helper()
	path = filepath.Join(dir, "state.json")
	m, err := store.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := m.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o1", Hash: store.HashKey("key")}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateJoinToken(ctx, store.JoinToken{ID: "jt1", TokenHash: store.HashKey("join"), MaxUses: 3, Uses: 1}); err != nil {
		t.Fatal(err)
	}
	return path
}

func openAndLookup(t *testing.T, dir string) store.Store {
	t.Helper()
	st, err := openStore(context.Background(), &Config{DataDir: dir, Store: "sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.LookupAPIKey(context.Background(), store.HashKey("key")); err != nil {
		t.Fatalf("API key from state.json: %v", err)
	}
	return st
}

// A failed import stops the start and is retried at the next one; the state
// must not be skipped because the database file exists by then.
func TestFailedStateImportIsRetried(t *testing.T) {
	dir := t.TempDir()
	path := legacyState(t, dir)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, good[:len(good)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := openStore(context.Background(), &Config{DataDir: dir, Store: "sqlite"}); err == nil {
		st.Close()
		t.Fatal("start with a damaged state.json succeeded")
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	openAndLookup(t, dir)
}

// `sp token create` before the first start creates the database file; the
// state is imported all the same and both join tokens work.
func TestStateImportAfterTokenCreate(t *testing.T) {
	dir := t.TempDir()
	legacyState(t, dir)
	ctx := context.Background()
	pre, err := store.OpenSQLite(filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := pre.CreateJoinToken(ctx, store.JoinToken{ID: "jt2", TokenHash: store.HashKey("join2")}); err != nil {
		t.Fatal(err)
	}
	pre.Close()

	st := openAndLookup(t, dir).(store.JoinTokenStore)
	if tok, err := st.GetJoinToken(ctx, "jt1"); err != nil || tok.MaxUses != 3 || tok.Uses != 1 {
		t.Fatalf("join token from state.json: %+v %v", tok, err)
	}
	if _, err := st.GetJoinToken(ctx, "jt2"); err != nil {
		t.Fatalf("join token created before the import: %v", err)
	}
}

// A database that already has data keeps it: a stray state.json is left alone.
func TestStateImportLeavesUsedDatabase(t *testing.T) {
	dir := t.TempDir()
	path := legacyState(t, dir)
	ctx := context.Background()
	pre, err := store.OpenSQLite(filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := pre.CreateAPIKey(ctx, store.APIKey{ID: "k9", OwnerID: "o9", Hash: store.HashKey("mine")}); err != nil {
		t.Fatal(err)
	}
	pre.Close()
	st, err := openStore(ctx, &Config{DataDir: dir, Store: "sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.LookupAPIKey(ctx, store.HashKey("key")); err == nil {
		t.Fatal("state.json imported over existing data")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state.json: %v", err)
	}
}

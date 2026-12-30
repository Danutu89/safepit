package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

func TestMemoryStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		m, err := store.OpenFile(filepath.Join(t.TempDir(), "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	})
}

func TestMemoryNonPersistent(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store { return store.NewMemory() })
}

func TestMemoryCRUD(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.json")
	m, err := store.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	k := store.APIKey{ID: "k1", OwnerID: "o1", Hash: store.HashKey("secret"), Prefix: "sp_"}
	if err := m.CreateAPIKey(ctx, k); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateAPIKey(ctx, k); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if got, err := m.LookupAPIKey(ctx, store.HashKey("secret")); err != nil || got.OwnerID != "o1" {
		t.Fatalf("lookup: %+v %v", got, err)
	}
	if err := m.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := m.UpsertTemplate(ctx, store.Template{ID: "t", Name: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateSandbox(ctx, store.Sandbox{ID: "s1", OwnerID: "o1", TemplateID: "t", State: "running", Metadata: map[string]string{"a": "b"}}); err != nil {
		t.Fatal(err)
	}
	s, _ := m.GetSandbox(ctx, "s1")
	s.State = "paused"
	if err := m.UpdateSandbox(ctx, s); err != nil {
		t.Fatal(err)
	}
	m.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "create"})

	// Reopen from disk: everything is still there.
	m2, err := store.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := m2.GetSandbox(ctx, "s1"); err != nil || s.State != "paused" || s.Metadata["a"] != "b" {
		t.Fatalf("reload: %+v %v", s, err)
	}
	if u, _ := m2.ListUsage(ctx, "s1"); len(u) != 1 || u[0].ID != 1 {
		t.Fatalf("usage: %+v", u)
	}
	if err := m2.DeleteSandbox(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.GetSandbox(ctx, "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want not found after delete, got %v", err)
	}
	if list, _ := m2.ListSandboxes(ctx, "o1"); len(list) != 0 {
		t.Fatalf("deleted sandbox still listed")
	}
}

func TestSchemaHasFiveTables(t *testing.T) {
	for _, tbl := range []string{"api_keys", "nodes", "templates", "sandboxes", "usage_events"} {
		if !strings.Contains(store.PostgresSchema, "CREATE TABLE IF NOT EXISTS "+tbl+" ") {
			t.Errorf("schema.sql is missing table %s", tbl)
		}
	}
}

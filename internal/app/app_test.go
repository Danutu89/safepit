package app_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/store"
)

func TestPreviewSecretPersisted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("SAFEPIT_PREVIEW_SECRET", "")
	start := func() *app.App {
		t.Helper()
		a, err := app.Start(ctx, app.Config{
			Role: "gateway", DataDir: dir, Store: "memory", Listen: "127.0.0.1:0",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := start()
	path := filepath.Join(dir, "preview-secret")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("preview-secret mode = %v, want 0600", fi.Mode().Perm())
	}
	b1, _ := os.ReadFile(path)
	if len(strings.TrimSpace(string(b1))) < 32 {
		t.Fatalf("preview secret too short: %q", b1)
	}
	a.Close()
	a2 := start()
	defer a2.Close()
	b2, _ := os.ReadFile(path)
	if string(b1) != string(b2) {
		t.Fatal("preview secret changed across restarts")
	}
}

func TestSQLiteStoreDefaultAndStateImport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	legacy := filepath.Join(dir, "state.json")
	m, err := store.OpenFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	key := "sp_imported_key"
	if err := m.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o1", Name: "imported", Hash: store.HashKey(key), Prefix: "sp_imported"}); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(dir, "safepit.db")
	a, err := app.Start(ctx, app.Config{
		Role: "all", Runtime: "local", DataDir: dir, Store: "sqlite:" + dbPath,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state.json not renamed: %v", err)
	}
	if _, err := os.Stat(legacy + ".imported"); err != nil {
		t.Fatalf("state.json.imported missing: %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("sqlite db missing: %v", err)
	}

	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	req, _ := http.NewRequest("GET", a.URL+"/v1/sandboxes", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("imported key rejected: %d", resp.StatusCode)
	}

	// Creating a sandbox works against the SQLite store.
	req, _ = http.NewRequest("POST", a.URL+"/v1/sandboxes", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err = hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create on sqlite: %d", resp.StatusCode)
	}

	// Reopening an existing database does not re-import (and keeps the key).
	a.Close()
	a2, err := app.Start(ctx, app.Config{
		Role: "all", Runtime: "local", DataDir: dir, Store: "sqlite:" + dbPath,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	req, _ = http.NewRequest("GET", a2.URL+"/v1/sandboxes", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err = hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("key lost after reopen: %d", resp.StatusCode)
	}
}

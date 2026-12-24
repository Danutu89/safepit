package app_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/store"
)

// The first start on a store without API keys creates one; later starts don't,
// for every role that serves the API and also when that key was revoked since.
func TestOnlyAStoreWithoutKeysGetsOne(t *testing.T) {
	for _, tc := range []struct {
		name, role, store string
		ha                bool
	}{
		{"all", "all", "sqlite", false},
		{"all with a file store", "all", "file", false},
		{"all ha", "all", "sqlite", true},
		{"gateway", "gateway", "sqlite", false},
		{"gateway ha", "gateway", "sqlite", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := shortDir(t)
			start := func() *app.App {
				t.Helper()
				a, err := app.Start(ctx, app.Config{
					Role: tc.role, Runtime: "local", DataDir: dir, Store: tc.store, Listen: "127.0.0.1:0", HA: tc.ha,
					Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				})
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			a := start()
			key := a.APIKey
			a.Close()
			if key == "" {
				t.Fatal("the first start created no API key")
			}

			a = start()
			keys, err := a.Store.ListAPIKeys(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if a.APIKey != "" || !a.ExistingAPIKey || a.APIKeysRevoked || len(keys) != 1 {
				t.Errorf("second start: new key %t, existing %t, revoked %t, %d keys in the store", a.APIKey != "", a.ExistingAPIKey, a.APIKeysRevoked, len(keys))
			}
			if code := listStatus(t, a.URL, key); code != http.StatusOK {
				t.Errorf("the first key after a restart: %d", code)
			}
			for _, k := range keys {
				// A token of one sandbox is not a key to the server.
				if err := a.Store.CreateAPIKey(ctx, store.APIKey{ID: "bound", OwnerID: k.OwnerID, Hash: "h", SandboxID: "sb1", ParentID: k.ID}); err != nil {
					t.Fatal(err)
				}
				if err := a.Store.RevokeAPIKey(ctx, k.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if code := listStatus(t, a.URL, key); code != http.StatusUnauthorized {
				t.Errorf("revoked key: %d, want 401", code)
			}
			a.Close()

			a = start()
			defer a.Close()
			if a.APIKey != "" || !a.APIKeysRevoked {
				t.Errorf("start with the only key revoked: new key %t, revoked %t", a.APIKey != "", a.APIKeysRevoked)
			}
			if code := listStatus(t, a.URL, key); code != http.StatusUnauthorized {
				t.Errorf("revoked key after a restart: %d, want 401", code)
			}
		})
	}
}

// Nothing survives in the memory store, so each start has its own key.
func TestMemoryStoreGetsAKeyAtEveryStart(t *testing.T) {
	dir := t.TempDir()
	for range 2 {
		a, err := app.Start(context.Background(), app.Config{
			Role: "all", Runtime: "local", DataDir: filepath.Join(dir, "data"), Store: "memory", Listen: "127.0.0.1:0",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		code := listStatus(t, a.URL, a.APIKey)
		a.Close()
		if code != http.StatusOK {
			t.Fatalf("fresh key: %d", code)
		}
	}
}

func listStatus(t *testing.T, base, key string) int {
	t.Helper()
	req, err := http.NewRequest("GET", base+"/v1/sandboxes", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// shortDir keeps the replica's Unix socket path under the system's limit.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "spkey")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

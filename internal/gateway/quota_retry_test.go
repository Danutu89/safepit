package gateway

import (
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// Both quota paths (SQL transaction, in-process lock) must say when to retry.
func TestQuotaAnswerHasRetryAfter(t *testing.T) {
	sqlite, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	for name, st := range map[string]store.Store{"memory": store.NewMemory(), "sqlite": sqlite} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, st, func(c *Config) { c.MaxSandboxesPerOwner = 1 })
			s.addNode(http.NotFoundHandler())
			s.addSandbox("sb1", "a")
			for _, path := range []string{"/v1/sandboxes", "/v1/sandboxes/sb1/fork"} {
				rec := s.call(t.Context(), "a", "POST", path, "{}")
				if rec.Code != http.StatusTooManyRequests {
					t.Fatalf("%s: got %d %s, want 429", path, rec.Code, rec.Body)
				}
				if n, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || n <= 0 {
					t.Errorf("%s: Retry-After = %q", path, rec.Header().Get("Retry-After"))
				}
			}
		})
	}
}

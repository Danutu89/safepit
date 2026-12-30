package store_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// TestMeOfManySandboxes holds what GET /v1/me reads: counts, not the sandboxes
// that it counts.
func TestMeOfManySandboxes(t *testing.T) {
	st, err := store.OpenSQLiteWith("sqlite-counting", filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gw, err := gateway.New(gateway.Config{Store: st, Domain: "test.local", ReaperInterval: -1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	policy, err := gateway.EncodeKeyPolicy(&proto.KeyPolicy{MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	for id, p := range map[string]string{"open": "", "limited": policy} {
		if err := st.CreateAPIKey(t.Context(), store.APIKey{ID: id, OwnerID: "o", Name: id, Hash: store.HashKey(id), Policy: p, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	const many = 5000
	var sbs []store.Sandbox
	for i := range many {
		sbs = append(sbs, store.Sandbox{ID: fmt.Sprintf("s%d", i), OwnerID: "o", APIKeyID: "limited", TemplateID: "base",
			State: proto.StateHibernated, CreatedAt: time.Now().UTC()})
	}
	if err := st.CreateSandboxesWithQuota(t.Context(), sbs, store.Quota{}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"open", "limited"} {
		best := dbCost{rows: 1 << 40}
		for range 3 { // the first use of a key is written down
			before := dbNow()
			req := httptest.NewRequestWithContext(t.Context(), "GET", "http://api.test.local/v1/me", nil)
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			gw.Handler().ServeHTTP(rec, req)
			var me proto.Me
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || rec.Code != http.StatusOK || me.Sandboxes != many {
				t.Fatalf("%d %s, %v", rec.Code, rec.Body, err)
			}
			if got := dbNow().sub(before); got.rows < best.rows {
				best = got
			}
		}
		t.Logf("%s: %+v", key, best)
		// The key twice, and the count.
		if best.rows > 3 {
			t.Errorf("GET /v1/me with a key that is %s costs %+v with %d sandboxes, want at most 3 rows", key, best, many)
		}
	}
}

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func register(s *testServer, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/internal/v1/nodes/register", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	io.Copy(io.Discard, r.Body)
	return w
}

// A registration refused because the node is still online must not use up a
// single-use join token: the node retries until its old heartbeat expires.
func TestRefusedRegistrationKeepsJoinTokenUse(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	if err := st.CreateJoinToken(ctx, store.JoinToken{ID: "jt1", TokenHash: store.HashKey("once"), CreatedAt: time.Now(), MaxUses: 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertNode(ctx, store.Node{ID: "n1", State: "ready", TokenHash: "x", LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if w := register(s, "wrong", `{"id":"n1"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", w.Code)
	}
	for range 2 {
		if w := register(s, "once", `{"id":"n1"}`); w.Code != http.StatusConflict {
			t.Fatalf("online node: %d %s, want 409", w.Code, w.Body)
		}
	}
	if err := st.UpsertNode(ctx, store.Node{ID: "n1", State: "ready", TokenHash: "x", LastHeartbeat: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if w := register(s, "once", `{"id":"n1"}`); w.Code != http.StatusOK {
		t.Fatalf("offline node: %d %s, want 200", w.Code, w.Body)
	}
	if w := register(s, "once", `{"id":"n2"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("used token: %d, want 401", w.Code)
	}
}

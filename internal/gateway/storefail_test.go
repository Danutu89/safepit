package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// failingStore answers lookups with a database error while down is set.
type failingStore struct {
	*store.Memory
	down atomic.Bool
}

var errDBDown = errors.New("dial tcp 10.0.0.7:5432: password=hunter2: connection refused")

func (f *failingStore) LookupAPIKey(ctx context.Context, h string) (store.APIKey, error) {
	if f.down.Load() {
		return store.APIKey{}, errDBDown
	}
	return f.Memory.LookupAPIKey(ctx, h)
}

func (f *failingStore) GetSandbox(ctx context.Context, id string) (store.Sandbox, error) {
	if f.down.Load() {
		return store.Sandbox{}, errDBDown
	}
	return f.Memory.GetSandbox(ctx, id)
}

func (f *failingStore) GetNode(ctx context.Context, id string) (store.Node, error) {
	if f.down.Load() {
		return store.Node{}, errDBDown
	}
	return f.Memory.GetNode(ctx, id)
}

// A store that cannot answer must not look like a bad key, a missing sandbox
// or an unknown node: clients would give up, and nodes would register again
// (new token, tunnels dropped) after every database hiccup.
func TestStoreFailureIsNotAuthFailure(t *testing.T) {
	st := &failingStore{Memory: store.NewMemory()}
	s := newTestServer(t, st, nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")

	do := func(method, url, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	cases := []struct{ name, method, url, tok string }{
		{"api key", "GET", "http://api.test.local/v1/sandboxes", s.keys["a"]},
		{"preview", "GET", "http://8080-sb1.safepit.test.local/", ""},
		{"heartbeat", "POST", "http://api.test.local/internal/v1/nodes/n1/heartbeat", "node-token-1"},
		{"tunnel", "GET", "http://api.test.local/internal/v1/nodes/n1/tunnel", "node-token-1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := do(c.method, c.url, c.tok)
			st.down.Store(true)
			defer st.down.Store(false)
			rec := do(c.method, c.url, c.tok)
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("got %d %s, want 503 (with the store up: %d)", rec.Code, rec.Body, before.Code)
			}
			if strings.Contains(rec.Body.String(), "hunter2") {
				t.Errorf("the store error is sent to the caller: %s", rec.Body)
			}
		})
	}
	if rec := do("GET", "http://api.test.local/v1/sandboxes", "sp_wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong key: got %d", rec.Code)
	}
}

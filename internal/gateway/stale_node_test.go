package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// lateBody is a request body that arrives only after during has run, the way
// a slow or stalled node sends it.
type lateBody struct {
	during func()
	rest   io.Reader
}

func (b *lateBody) Read(p []byte) (int, error) {
	if b.during != nil {
		b.during()
		b.during = nil
	}
	return b.rest.Read(p)
}

// heartbeatDuring runs f between the read of the node's row and the write of it.
func heartbeatDuring(s *testServer, token string, f func()) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/internal/v1/nodes/n1/heartbeat", &lateBody{during: f, rest: strings.NewReader(`{}`)})
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func decodeInto[T any](t *testing.T, w *httptest.ResponseRecorder) (v T) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s, want 200", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func eachStore(t *testing.T, f func(t *testing.T, st fullStore)) {
	t.Run("memory", func(t *testing.T) { f(t, store.NewMemory()) })
	t.Run("sqlite", func(t *testing.T) {
		st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		f(t, st)
	})
}

// A heartbeat whose body is still on its way while the node's token changes
// must not write the row it read before: that made the old token valid again
// and refused the new one.
func TestLateHeartbeatKeepsTheNewToken(t *testing.T) {
	const join = "join-token"
	for name, change := range map[string]func(t *testing.T, s *testServer, st fullStore, old string) string{
		"revoked and registered again": func(t *testing.T, s *testServer, st fullStore, old string) string {
			if err := st.RevokeNodeToken(context.Background(), "n1", time.Now()); err != nil {
				t.Fatal(err)
			}
			return decodeInto[proto.RegisterNodeResponse](t, register(s, join, `{"id":"n1"}`)).NodeToken
		},
		"registered again with its own token": func(t *testing.T, s *testServer, st fullStore, old string) string {
			r := httptest.NewRequest("POST", "/internal/v1/nodes/register", strings.NewReader(`{"id":"n1"}`))
			r.Header.Set(proto.HeaderNodeToken, old)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			return decodeInto[proto.RegisterNodeResponse](t, w).NodeToken
		},
		"rotated": func(t *testing.T, s *testServer, st fullStore, old string) string {
			if err := st.RequestNodeTokenRotation(context.Background(), "n1"); err != nil {
				t.Fatal(err)
			}
			next := decodeInto[proto.HeartbeatResponse](t, heartbeatDuring(s, old, nil)).NodeToken
			if w := heartbeatDuring(s, next, nil); w.Code != http.StatusNoContent {
				t.Fatalf("first heartbeat with the new token: %d %s", w.Code, w.Body)
			}
			return next
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, st fullStore) {
				s := newTestServer(t, st, nil)
				if err := st.CreateJoinToken(context.Background(), store.JoinToken{ID: "jt1", TokenHash: store.HashKey(join), CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				old := decodeInto[proto.RegisterNodeResponse](t, register(s, join, `{"id":"n1"}`)).NodeToken
				var next string
				if w := heartbeatDuring(s, old, func() { next = change(t, s, st, old) }); w.Code != http.StatusNotFound {
					t.Errorf("late heartbeat with the replaced token: %d %s, want 404", w.Code, w.Body)
				}
				if w := heartbeatDuring(s, old, nil); w.Code != http.StatusNotFound {
					t.Errorf("replaced token: %d %s, want 404", w.Code, w.Body)
				}
				if w := heartbeatDuring(s, next, nil); w.Code != http.StatusNoContent {
					t.Errorf("new token: %d %s, want 204", w.Code, w.Body)
				}
			})
		})
	}
}

// changingStore runs a change right after a read of a node's row.
type changingStore struct {
	*store.Memory
	after func()
}

func (c *changingStore) GetNode(ctx context.Context, id string) (store.Node, error) {
	n, err := c.Memory.GetNode(ctx, id)
	if f := c.after; f != nil {
		c.after = nil
		f()
	}
	return n, err
}

// A node registering again with its own token while the operator revokes it
// stays revoked.
func TestRevokeDuringRegistrationHolds(t *testing.T) {
	ctx := context.Background()
	st := &changingStore{Memory: store.NewMemory()}
	s := newTestServer(t, st, nil)
	if err := st.UpsertNode(ctx, store.Node{ID: "n1", State: "ready", TokenHash: store.HashKey("own"), LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	st.after = func() {
		if err := st.RevokeNodeToken(ctx, "n1", time.Now()); err != nil {
			t.Error(err)
		}
	}
	r := httptest.NewRequest("POST", "/internal/v1/nodes/register", strings.NewReader(`{"id":"n1"}`))
	r.Header.Set(proto.HeaderNodeToken, "own")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if n, err := st.GetNode(ctx, "n1"); err != nil || n.State != "revoked" || w.Code == http.StatusOK {
		t.Fatalf("answer %d, node %+v, %v: want it still revoked", w.Code, n, err)
	}
}

// Two requests with a pending token race to promote it: both are let in.
func TestConcurrentPromotionsBothPass(t *testing.T) {
	ctx := context.Background()
	st := &changingStore{Memory: store.NewMemory()}
	s := newTestServer(t, st, nil)
	s.addNode(http.NotFoundHandler())
	n, err := st.GetNode(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.PendingTokenHash = store.HashKey("next")
	if err := st.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	st.after = func() {
		if w := heartbeatDuring(s, "next", nil); w.Code != http.StatusNoContent {
			t.Errorf("first: %d %s", w.Code, w.Body)
		}
	}
	if w := heartbeatDuring(s, "next", nil); w.Code != http.StatusNoContent {
		t.Errorf("second: %d %s", w.Code, w.Body)
	}
}

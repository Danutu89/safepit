package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// rotationStore runs afterWrite once, right after a node's row was written and
// before the writer goes on, and afterList once, after ListNodes read its rows
// and before the caller sees them.
type rotationStore struct {
	*store.Memory
	afterWrite, afterList atomic.Pointer[func()]
}

func runOnce(p *atomic.Pointer[func()]) {
	if h := p.Swap(nil); h != nil {
		(*h)()
	}
}

func (s *rotationStore) UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error) {
	wrote, err := s.Memory.UpsertNodeIfNotRevoked(ctx, n, read)
	runOnce(&s.afterWrite)
	return wrote, err
}

func (s *rotationStore) ListNodes(ctx context.Context) ([]store.Node, error) {
	rows, err := s.Memory.ListNodes(ctx)
	runOnce(&s.afterList)
	return rows, err
}

// A node whose token is just being rotated keeps its connection, whatever the
// periodic node sync reads in between; one whose token was replaced by somebody
// else loses it.
func TestNodeSyncDuringTokenRotation(t *testing.T) {
	setup := func(t *testing.T) (*rotationStore, *testServer, func(path, tok string, h map[string]string) *httptest.ResponseRecorder, string) {
		st := &rotationStore{Memory: store.NewMemory()}
		s := newTestServer(t, st, func(c *Config) { c.JoinToken = "join" })
		s.baseCancel() // stop the periodic loop: the test drives syncNodes itself
		call := func(path, tok string, h map[string]string) *httptest.ResponseRecorder {
			method := "POST"
			if strings.HasSuffix(path, "/tunnel") {
				method = "GET"
			}
			req := httptest.NewRequest(method, "/internal/v1/nodes/"+path, strings.NewReader(`{"id":"n1","runtime":"local"}`))
			req.Header.Set("Authorization", "Bearer "+tok)
			for k, v := range h {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			return rec
		}
		rec := call("register", "join", nil)
		var out proto.RegisterNodeResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
		if err := st.RequestNodeTokenRotation(context.Background(), "n1"); err != nil {
			t.Fatal(err)
		}
		return st, s, call, out.NodeToken
	}
	// pending has a heartbeat with the old token bring the new one.
	pending := func(t *testing.T, call func(string, string, map[string]string) *httptest.ResponseRecorder, old string) string {
		rec := call("n1/heartbeat", old, nil)
		var out proto.HeartbeatResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.NodeToken == "" {
			t.Fatalf("heartbeat with the old token: %d %s", rec.Code, rec.Body)
		}
		return out.NodeToken
	}
	keeps := func(t *testing.T, s *testServer, tok string) {
		t.Helper()
		nc, ok := s.nodes.get("n1")
		if !ok {
			t.Fatal("the sync dropped a node whose token was being rotated")
		}
		if nc.getToken() != tok {
			t.Fatal("the node connection does not hold the new token")
		}
	}

	t.Run("heartbeat", func(t *testing.T) {
		st, s, call, old := setup(t)
		tok := pending(t, call, old)
		sync := s.syncNodes
		st.afterWrite.Store(&sync)
		if rec := call("n1/heartbeat", tok, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("heartbeat with the new token: %d %s", rec.Code, rec.Body)
		}
		keeps(t, s, tok)
		s.syncNodes()
		keeps(t, s, tok)
	})
	t.Run("tunnel", func(t *testing.T) {
		st, s, call, old := setup(t)
		tok := pending(t, call, old)
		sync := s.syncNodes
		st.afterWrite.Store(&sync)
		// The recorder can't be hijacked, so the tunnel itself fails, after the
		// token was promoted.
		call("n1/tunnel", tok, map[string]string{"Upgrade": tunnelUpgrade})
		if st.afterWrite.Load() != nil {
			t.Fatal("the tunnel did not promote the token")
		}
		keeps(t, s, tok)
	})
	t.Run("rows read before", func(t *testing.T) {
		st, s, call, old := setup(t)
		tok := ""
		rotate := func() {
			tok = pending(t, call, old)
			call("n1/heartbeat", tok, nil)
		}
		st.afterList.Store(&rotate)
		s.syncNodes()
		keeps(t, s, tok)
	})
	t.Run("replaced", func(t *testing.T) {
		st, s, _, _ := setup(t)
		n, err := st.GetNode(context.Background(), "n1")
		if err != nil {
			t.Fatal(err)
		}
		n.TokenHash = store.HashKey("spn_of_another_gateway")
		if err := st.UpsertNode(context.Background(), n); err != nil {
			t.Fatal(err)
		}
		s.syncNodes()
		if _, ok := s.nodes.get("n1"); ok {
			t.Fatal("the sync kept a connection whose token was replaced")
		}
	})
}

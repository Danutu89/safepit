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

// lateListStore runs hook once, after ListNodes read its rows and before the
// caller sees them.
type lateListStore struct {
	*store.Memory
	hook atomic.Pointer[func()]
}

func (s *lateListStore) ListNodes(ctx context.Context) ([]store.Node, error) {
	rows, err := s.Memory.ListNodes(ctx)
	if h := s.hook.Swap(nil); h != nil {
		(*h)()
	}
	return rows, err
}

// The periodic node sync must not drop a node that registers while the sync
// is reading the node rows.
func TestNodeSyncKeepsNodeRegisteredMeanwhile(t *testing.T) {
	st := &lateListStore{Memory: store.NewMemory()}
	s := newTestServer(t, st, func(c *Config) { c.JoinToken = "join" })
	s.baseCancel() // stop the periodic loop: the test drives syncNodes itself

	register := func(prev string) string {
		req := httptest.NewRequest("POST", "/internal/v1/nodes/register", strings.NewReader(`{"id":"n1","runtime":"local"}`))
		req.Header.Set("Authorization", "Bearer join")
		req.Header.Set(proto.HeaderNodeToken, prev)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		var out proto.RegisterNodeResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
		return out.NodeToken
	}
	tok := ""
	for _, name := range []string{"first registration", "registration again"} {
		hook := func() { tok = register(tok) }
		st.hook.Store(&hook)
		s.syncNodes()
		nc, ok := s.nodes.get("n1")
		if !ok {
			t.Fatalf("%s: the sync dropped the node that just registered", name)
		}
		if nc.getToken() != tok {
			t.Fatalf("%s: the node connection does not hold the new token", name)
		}
	}
}

package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// testServer is a gateway over st with no reaper loop, one API key per owner
// ("a" and "b"), and requests served in process.
type testServer struct {
	*Server
	t    testing.TB
	keys map[string]string
}

func newTestServer(t testing.TB, st store.Store, mod func(*Config)) *testServer {
	t.Helper()
	cfg := Config{
		Store:          st,
		ReaperInterval: -1,
		Domain:         "test.local",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ts := &testServer{Server: s, t: t, keys: map[string]string{}}
	for _, o := range []string{"a", "b"} {
		k, err := s.CreateAPIKey(context.Background(), o, "test")
		if err != nil {
			t.Fatal(err)
		}
		ts.keys[o] = k
	}
	return ts
}

// keyID is the id of owner's key.
func (s *testServer) keyID(owner string) string {
	s.t.Helper()
	k, err := s.cfg.Store.LookupAPIKey(s.t.Context(), store.HashKey(s.keys[owner]))
	if err != nil {
		s.t.Fatal(err)
	}
	return k.ID
}

func (s *testServer) call(ctx context.Context, owner, method, path, body string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(method, "http://api.test.local"+path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+s.keys[owner])
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// addNode registers node "n1" served by h in direct mode.
func (s *testServer) addNode(h http.Handler) *httptest.Server {
	s.t.Helper()
	ts := httptest.NewServer(h)
	s.t.Cleanup(ts.Close)
	const tok = "node-token-1"
	now := time.Now().UTC()
	if err := s.cfg.Store.UpsertNode(context.Background(), store.Node{
		ID: "n1", URL: ts.URL, Runtime: "local", State: "ready", Capacity: 10,
		TokenHash: store.HashKey(tok), LastHeartbeat: now, TokenIssuedAt: now, CreatedAt: now,
	}); err != nil {
		s.t.Fatal(err)
	}
	s.nodes.put(newNodeConn("n1", tok, ts.URL))
	return ts
}

func (s *testServer) addSandbox(id, owner string) {
	s.t.Helper()
	if err := s.cfg.Store.CreateSandbox(context.Background(), store.Sandbox{
		ID: id, OwnerID: owner, TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateRunning,
	}); err != nil {
		s.t.Fatal(err)
	}
}

// Whatever runs inside a sandbox may answer a guest call with a redirect. The
// gateway must not follow it: the retry would carry the node token to any
// host, or reach another owner's sandbox on the same node.
func TestNodeClientsDoNotFollowRedirects(t *testing.T) {
	leaked := make(chan string, 4)
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked <- r.Header.Get(proto.HeaderNodeToken)
		io.WriteString(w, "from elsewhere")
	}))
	defer evil.Close()

	for _, tc := range []struct{ name, location string }{
		{"other host", evil.URL + "/x"},
		{"other sandbox", "/internal/v1/sandboxes/sbvictim/guest/v1/files?path=/secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, store.NewMemory(), nil)
			victimRead := false
			s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/sbvictim/") {
					victimRead = true
					io.WriteString(w, "victim data")
					return
				}
				http.Redirect(w, r, tc.location, http.StatusFound)
			}))
			s.addSandbox("sbevil", "a")
			s.addSandbox("sbvictim", "b")

			rec := s.call(t.Context(), "a", "POST", "/mcp/sbevil",
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"/x"}}}`)
			if b := rec.Body.String(); strings.Contains(b, "victim data") || strings.Contains(b, "from elsewhere") {
				t.Errorf("redirect target's content returned to the caller: %s", b)
			}
			nc, _ := s.nodes.get("n1")
			if err := nc.do(t.Context(), http.MethodGet, "/internal/v1/sandboxes/sbevil", nil, nil); err == nil {
				t.Error("a redirect answer from the node counts as success")
			}
			if victimRead {
				t.Error("the gateway followed the redirect into another owner's sandbox")
			}
			select {
			case tok := <-leaked:
				t.Errorf("the gateway followed the redirect to another host (node token sent: %v)", tok != "")
			default:
			}
		})
	}
}

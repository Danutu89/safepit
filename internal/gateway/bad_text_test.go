package gateway

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/store"
)

// pickyStore refuses what Postgres refuses and memory takes: NUL bytes and
// invalid UTF-8 in text, numbers over 32 bits, keys too long for an index.
type pickyStore struct{ *store.Memory }

var errPicky = errors.New("ERROR: invalid byte sequence for encoding \"UTF8\": 0x00 (SQLSTATE 22021)")

func pickyText(ss ...string) error {
	for _, s := range ss {
		if strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
			return errPicky
		}
	}
	return nil
}

func pickyNode(n store.Node) error {
	for _, v := range []int{n.Capacity, n.Sandboxes} {
		if v > math.MaxInt32 || v < math.MinInt32 {
			return errPicky
		}
	}
	if len(n.ID) > 2000 {
		return errPicky
	}
	return pickyText(n.ID, n.URL, n.Runtime, n.Version, n.CPUTemplate)
}

func pickySandbox(sb store.Sandbox) error {
	for k, v := range sb.Metadata {
		if err := pickyText(k, v); err != nil {
			return err
		}
	}
	return pickyText(sb.ID, sb.TemplateID, sb.NodeID, sb.Runtime, sb.State, sb.PreviewAuth)
}

func (s pickyStore) GetSandbox(ctx context.Context, id string) (store.Sandbox, error) {
	if err := pickyText(id); err != nil {
		return store.Sandbox{}, err
	}
	return s.Memory.GetSandbox(ctx, id)
}

func (s pickyStore) GetAPIKey(ctx context.Context, id string) (store.APIKey, error) {
	if err := pickyText(id); err != nil {
		return store.APIKey{}, err
	}
	return s.Memory.GetAPIKey(ctx, id)
}

func (s pickyStore) GetTemplate(ctx context.Context, id string) (store.Template, error) {
	if err := pickyText(id); err != nil {
		return store.Template{}, err
	}
	return s.Memory.GetTemplate(ctx, id)
}

func (s pickyStore) GetNode(ctx context.Context, id string) (store.Node, error) {
	if err := pickyText(id); err != nil {
		return store.Node{}, err
	}
	return s.Memory.GetNode(ctx, id)
}

func (s pickyStore) CreateSandbox(ctx context.Context, sb store.Sandbox) error {
	if err := pickySandbox(sb); err != nil {
		return err
	}
	return s.Memory.CreateSandbox(ctx, sb)
}

func (s pickyStore) CreateSandboxWithQuota(ctx context.Context, sb store.Sandbox, q store.Quota) error {
	if err := pickySandbox(sb); err != nil {
		return err
	}
	return s.Memory.CreateSandboxWithQuota(ctx, sb, q)
}

func (s pickyStore) UpsertNode(ctx context.Context, n store.Node) error {
	if err := pickyNode(n); err != nil {
		return err
	}
	return s.Memory.UpsertNode(ctx, n)
}

func (s pickyStore) UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error) {
	if err := pickyNode(n); err != nil {
		return false, err
	}
	return s.Memory.UpsertNodeIfNotRevoked(ctx, n, read)
}

// What Postgres cannot store is the caller's mistake: a 4xx, and never a use
// of the join token.
func TestUnstorableTextIsRefused(t *testing.T) {
	const join, nodeTok = "join-token-for-this-test", "node-token-for-this-test"
	st := pickyStore{store.NewMemory()}
	s := newTestServer(t, st, func(c *Config) { c.DefaultTemplate = "base" })
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"state":"running"}`)) }))
	s.addSandbox("sb1", "a")
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.CreateJoinToken(ctx, store.JoinToken{ID: "jt1", TokenHash: store.HashKey(join), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	n1, err := st.GetNode(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertNode(ctx, store.Node{ID: "n2", URL: n1.URL, State: "ready", TokenHash: store.HashKey(nodeTok), LastHeartbeat: now, TokenIssuedAt: now}); err != nil {
		t.Fatal(err)
	}
	s.nodes.put(newNodeConn("n2", nodeTok, n1.URL))
	key, err := s.CreateAPIKey(ctx, "a", "test")
	if err != nil {
		t.Fatal(err)
	}
	const reg, beat = "/internal/v1/nodes/register", "/internal/v1/nodes/n2/heartbeat"
	for _, c := range []struct {
		auth, method, target, body string
		want                       int
	}{
		{key, "GET", "/v1/sandboxes/%00", "", 400},
		{key, "GET", "/v1/sandboxes/%ff", "", 400},
		{key, "POST", "/mcp/%00", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 400},
		{key, "POST", "/v1/sandboxes", `{"template":"\u0000"}`, 400},
		{key, "POST", "/v1/sandboxes", `{"metadata":{"a":"\u0000"}}`, 400},
		{key, "POST", "/v1/sandboxes", `{"metadata":{"\u0000":"a"}}`, 400},
		{key, "POST", "/v1/sandboxes", "{\"metadata\":{\"a\":\"\xff\"}}", 201}, // JSON decoding repairs it
		{key, "POST", "/v1/sandboxes/sb1/fork", `{"metadata":{"a":"\u0000"}}`, 400},
		{"", "POST", reg, `{"id":"\u0000"}`, 400},
		{join, "POST", reg, `{"id":"n3","runtime":"\u0000"}`, 400},
		{join, "POST", reg, `{"id":"n3","version":"\u0000"}`, 400},
		{join, "POST", reg, `{"id":"n3","cpu_template":"\u0000"}`, 400},
		{join, "POST", reg, `{"id":"n3","capacity":3000000000}`, 400},
		{join, "POST", reg, `{"id":"` + strings.Repeat("n", 3000) + `"}`, 400},
		{join, "POST", reg, `{"id":"a/b"}`, 400}, // could never send a heartbeat
		{join, "POST", reg, `{"id":".."}`, 400},
		{nodeTok, "POST", "/internal/v1/nodes/%00/heartbeat", `{}`, 400},
		{nodeTok, "POST", beat, `{"cpu_template":"\u0000"}`, 400},
		{nodeTok, "POST", beat, `{"sandboxes":3000000000}`, 400},
	} {
		r := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
		r.Header.Set("Authorization", "Bearer "+c.auth)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s %s %.60s: %d %.120s, want %d", c.method, c.target, c.body, w.Code, w.Body, c.want)
		}
	}
	if j, err := st.GetJoinToken(ctx, "jt1"); err != nil || j.Uses != 0 {
		t.Errorf("refused registrations used the join token %d times (%v)", j.Uses, err)
	}
}

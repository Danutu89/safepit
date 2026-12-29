package gateway

import (
	"encoding/json"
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

// addAdmin makes an admin token that adm uses.
func (s *testServer) addAdmin() store.AdminToken {
	s.t.Helper()
	token, prefix := NewAdminToken()
	t := store.AdminToken{ID: NewAdminID(), Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now().UTC()}
	if err := s.cfg.Store.CreateAdminToken(s.t.Context(), t); err != nil {
		s.t.Fatal(err)
	}
	s.keys["admin"] = token
	return t
}

// adm sends a request to the admin address with header, as "Name: value".
func (s *testServer) adm(method, path, body string, header ...string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequestWithContext(s.t.Context(), method, "http://admin.local"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.keys["admin"])
	for _, h := range header {
		name, value, _ := strings.Cut(h, ": ")
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	s.AdminHandler().ServeHTTP(rec, req)
	return rec
}

// admIn is adm for an answer of status code, which it reads into a T.
func admIn[T any](s *testServer, code int, method, path, body string, header ...string) (out T) {
	s.t.Helper()
	rec := s.adm(method, path, body, header...)
	if rec.Code != code {
		s.t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, rec.Code, rec.Body, code)
	}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			s.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	return out
}

func (s *testServer) admCode(status int, code, method, path, body string, header ...string) {
	s.t.Helper()
	if e := admIn[apiErrorBody](s, status, method, path, body, header...); e.Code != code {
		s.t.Fatalf("%s %s: code %q (%s), want %q", method, path, e.Code, e.Error, code)
	}
}

// Neither credential opens what the other does, on any address and any route.
func TestAPIKeysNeverReachTheAdminAPI(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	s.addAdmin()
	s.addKey("limited", &proto.KeyPolicy{}, "")
	id := s.make("a", `{}`)
	s.addKey("bound", nil, id)
	admin := s.keys["admin"]

	paths := []string{"/v1/sandboxes", "/v1/me", "/mcp", "/admin/v1/nothing", "/", "/healthz"}
	for _, route := range registeredRoutes(t) {
		if _, path, _ := strings.Cut(route, " "); strings.HasPrefix(path, "/admin/") {
			paths = append(paths, pathParam.ReplaceAllString(path, "a"))
		}
	}
	for _, path := range paths {
		for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			for _, key := range []string{"a", "limited", "bound", "nobody"} {
				s.keys["admin"] = s.keys[key]
				if rec := s.adm(method, path, "{}", proto.HeaderOwner+": a"); rec.Code != http.StatusUnauthorized {
					t.Fatalf("admin address, key %s, %s %s: %d %s", key, method, path, rec.Code, rec.Body)
				}
			}
			if strings.HasPrefix(path, "/admin/") {
				for _, key := range []string{"a", "limited"} {
					if rec := s.call(t.Context(), key, method, path, "{}"); rec.Code != http.StatusNotFound {
						t.Fatalf("main address, %s %s: %d", method, path, rec.Code)
					}
				}
			}
		}
	}
	s.keys["admin"] = admin
	for _, path := range []string{"/v1/sandboxes", "/v1/me", "/mcp"} {
		if rec := s.call(t.Context(), "admin", "POST", path, "{}"); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("an admin token on the main address, %s: %d %s", path, rec.Code, rec.Body)
		}
	}
	s.want(http.StatusUnauthorized, "admin", "GET", "/v1/sandboxes", "")
	// The headers of the admin address mean nothing to a key.
	rec := s.callWith("b", "GET", "/v1/sandboxes", "", map[string]string{proto.HeaderOwner: "a", proto.HeaderActor: "x"})
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAdminAddress(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	tok := s.addAdmin()
	info := admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", "")
	if len(info.Features) == 0 || info.Version == "" {
		t.Fatalf("%+v", info)
	}
	if got, err := s.cfg.Store.GetAdminToken(t.Context(), tok.ID); err != nil || got.LastUsedAt == nil {
		t.Fatalf("%+v %v", got, err)
	}
	s.admCode(403, "forbidden", "GET", "/admin/v1", "", "Origin: http://admin.local")
	s.admCode(404, "not_found", "GET", "/admin/v1/nothing", "")
	s.admCode(404, "not_found", "GET", "/healthz", "")
	s.admCode(404, "not_found", "POST", "/internal/v1/nodes/register", "{}")
	if rec := s.adm("PUT", "/admin/v1/nodes", ""); rec.Code != 405 || !strings.Contains(rec.Header().Get("Allow"), "GET") {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}

	next, prefix := NewAdminToken()
	if err := s.cfg.Store.RotateAdminToken(t.Context(), tok.ID, store.HashKey(next), prefix, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := s.keys["admin"]
	for _, s.keys["admin"] = range []string{old, next} {
		admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", "")
	}
	if err := s.cfg.Store.RevokeAdminToken(t.Context(), tok.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, s.keys["admin"] = range []string{old, next} {
		s.admCode(401, "unauthorized", "GET", "/admin/v1", "")
	}
}

func TestAdminActsForAnOwner(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	tok := s.addAdmin()
	theirs, others := s.make("a", `{}`), s.make("b", `{}`)
	forA := proto.HeaderOwner + ": a"

	for _, header := range [][]string{nil, {proto.HeaderOwner + ": "}, {proto.HeaderOwner + ": %zz"}} {
		s.admCode(400, proto.CodeOwnerRequired, "GET", "/v1/sandboxes", "", header...)
		s.admCode(400, proto.CodeOwnerRequired, "POST", "/mcp", "{}", header...)
	}
	s.admCode(400, "invalid_request", "GET", "/v1/sandboxes", "", forA, proto.HeaderActor+": two words")

	list := admIn[[]proto.Sandbox](s, 200, "GET", "/v1/sandboxes", "", forA, proto.HeaderActor+": user_1")
	if len(list) != 1 || list[0].ID != theirs {
		t.Fatalf("%+v", list)
	}
	s.admCode(404, "not_found", "GET", "/v1/sandboxes/"+others, "", forA)
	s.admCode(404, "not_found", "DELETE", "/v1/sandboxes/"+others, "", forA)
	if me := admIn[proto.Me](s, 200, "GET", "/v1/me", "", forA); me.OwnerID != "a" || me.KeyID != "" || me.Limits != nil || me.Sandboxes != 1 {
		t.Fatalf("%+v", me)
	}

	sb := admIn[proto.Sandbox](s, 201, "POST", "/v1/sandboxes", `{"preview_auth":"token"}`, forA)
	row, err := s.cfg.Store.GetSandbox(t.Context(), sb.ID)
	if err != nil || row.OwnerID != "a" || row.APIKeyID != "" {
		t.Fatalf("%+v %v", row, err)
	}
	s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+sb.ID, "")
	s.addKey("limited", &proto.KeyPolicy{}, "")
	s.want(http.StatusNotFound, "limited", "GET", "/v1/sandboxes/"+sb.ID, "")

	// What was made with the token works on the main address until it is revoked.
	minted := admIn[proto.MCPToken](s, 201, "POST", "/v1/sandboxes/"+sb.ID+"/mcp-token", "", forA)
	s.keys["bound"] = minted.Token
	ping := func() int {
		return s.call(t.Context(), "bound", "POST", "/mcp/"+sb.ID, `{"jsonrpc":"2.0","id":1,"method":"ping"}`).Code
	}
	url := admIn[map[string]string](s, 200, "GET", "/v1/sandboxes/"+sb.ID+"/preview/8000", "", forA)["url"]
	_, preview, _ := strings.Cut(url, "safepit_token=")
	link := s.streamToken(row, streamLink{keyID: caller{admin: tok.ID}.linkID(), expires: time.Now().Add(time.Hour).Unix()})
	works := func() [3]bool {
		ok, err := s.validPreviewToken(t.Context(), sb.ID, 8000, preview)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = s.openStream(t.Context(), sb.ID, link)
		return [3]bool{ping() != http.StatusUnauthorized, ok, err == nil}
	}
	if got := works(); got != [3]bool{true, true, true} {
		t.Fatalf("token, preview, desktop: %v", got)
	}
	if err := s.cfg.Store.RotateAdminToken(t.Context(), tok.ID, "h", "spa_", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := works(); got != [3]bool{true, true, true} {
		t.Fatalf("after a rotation: %v", got)
	}
	if err := s.cfg.Store.RevokeAdminToken(t.Context(), tok.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := works(); got != [3]bool{} {
		t.Fatalf("after the token was revoked: %v", got)
	}
}

// A tunnel opened with the admin token ends when that is revoked.
func TestAdminTunnelEndsWithItsToken(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), func(c *Config) { c.TunnelKeyCheck = 5 * time.Millisecond })
	tok := s.addAdmin()
	ended := make(chan struct{})
	go s.watchTunnelKey(t.Context(), caller{owner: "a", admin: tok.ID, tokenID: tok.ID}, func() { close(ended) })
	select {
	case <-ended:
		t.Fatal("it ended with a token that works")
	case <-time.After(50 * time.Millisecond):
	}
	if err := s.cfg.Store.RevokeAdminToken(t.Context(), tok.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("it goes on")
	}
}

// Neither the node nor the sandbox sees who asked.
func TestAdminHeadersStayInTheGateway(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addAdmin()
	got := make(chan http.Header, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		io.WriteString(w, "{}")
	}))
	s.addSandbox("sb1", "a")
	if rec := s.adm("GET", "/v1/sandboxes/sb1/status", "", proto.HeaderOwner+": a", proto.HeaderActor+": user_1"); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	h := <-got
	for _, name := range []string{"Authorization", "X-API-Key", proto.HeaderOwner, proto.HeaderActor} {
		if v := h.Get(name); v != "" {
			t.Errorf("%s reached the node: %q", name, v)
		}
	}
}

func TestAdminKeys(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	s.addAdmin()
	s.putSecret("gh", "github.com", "v")
	const keys = "/admin/v1/owners/a/keys"

	made := admIn[proto.NewKey](s, 201, "POST", keys, `{"name":"ci","policy":{"max_concurrent":1,"max_ttl_sec":60}}`)
	if made.OwnerID != "a" || made.Name != "ci" || made.Policy == nil || made.Policy.MaxConcurrent != 1 || made.Prefix != made.Key[:12] {
		t.Fatalf("%+v", made)
	}
	s.keys["ci"] = made.Key
	s.make("ci", `{}`)
	s.want(429, "ci", "POST", "/v1/sandboxes", `{}`)
	got := admIn[proto.AdminKey](s, 200, "PATCH", keys+"/"+made.ID, `{"name":"ci 2","policy":{"max_concurrent":2}}`)
	if got.Name != "ci 2" || got.Policy.MaxConcurrent != 2 || got.Policy.MaxTTLSec != 0 {
		t.Fatalf("%+v", got)
	}
	s.make("ci", `{}`)
	if got = admIn[proto.AdminKey](s, 200, "PATCH", keys+"/"+made.ID, `{"policy":{}}`); got.Policy == nil {
		t.Fatal("an empty policy lifted the limits")
	}
	if got = admIn[proto.AdminKey](s, 200, "PATCH", keys+"/"+made.ID, `{"remove_policy":true}`); got.Policy != nil || got.Name != "ci 2" {
		t.Fatalf("%+v", got)
	}

	for body, path := range map[string]string{
		`{"policy":{"secrets":["none"]}}`:             keys,
		`{"policy":{"max_ttl_sec":-1}}`:               keys,
		`{"policy":{"max_ttl":1}}`:                    keys,
		`{"name":"a\nb"}`:                             keys,
		`{"name":"` + strings.Repeat("x", 201) + `"}`: keys,
		`{}`:           "/admin/v1/owners/-x/keys",
		`{"name":"x"}`: "/admin/v1/owners/two%20words/keys",
		`{"policy":{"egress":{"credentials":[{"domain":"x.org","header":"H","value":"v"}]}}}`: keys,
	} {
		s.admCode(400, "invalid_request", "POST", path, body)
	}
	s.admCode(400, "invalid_request", "PATCH", keys+"/"+made.ID, `{"policy":{},"remove_policy":true}`)

	// Another owner's key is not there.
	for _, method := range []string{"GET", "PATCH", "DELETE"} {
		s.admCode(404, "not_found", method, "/admin/v1/owners/b/keys/"+made.ID, `{}`)
	}
	s.want(http.StatusOK, "ci", "GET", "/v1/me", "")

	s.addKey("bound", nil, "sb1")
	s.admCode(409, "conflict", "PATCH", keys+"/keybound", `{"policy":{}}`)
	admIn[any](s, 204, "DELETE", keys+"/"+made.ID, "")
	admIn[any](s, 204, "DELETE", keys+"/"+made.ID, "")
	s.want(http.StatusUnauthorized, "ci", "GET", "/v1/me", "")
	s.admCode(409, "conflict", "PATCH", keys+"/"+made.ID, `{"name":"x"}`)

	ids := func(query string) (out []string) {
		for {
			rec := s.adm("GET", keys+query, "")
			var page []proto.AdminKey
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			for _, k := range page {
				out = append(out, k.ID)
			}
			next := rec.Header().Get(proto.HeaderNextCursor)
			if next == "" {
				return out
			}
			query = strings.Split(query, "&cursor=")[0] + "&cursor=" + next
		}
	}
	for query, want := range map[string]int{"?limit=1": 1, "?state=revoked&limit=1": 1, "?state=all&limit=1": 2, "?state=all&bound=true&limit=1": 3, "?state=all&bound=true&limit=2": 3} {
		if got := ids(query); len(got) != want {
			t.Errorf("%s: %v", query, got)
		}
	}
	for _, query := range []string{"?limit=0", "?limit=x", "?cursor=x", "?state=x", "?bound=x"} {
		s.admCode(400, "invalid_request", "GET", keys+query, "")
	}

	// A policy that a newer version wrote doesn't look like none.
	if err := s.cfg.Store.SetAPIKeyPolicy(t.Context(), s.keyID("a"), `{"new":1}`); err != nil {
		t.Fatal(err)
	}
	if k := admIn[proto.AdminKey](s, 200, "GET", keys+"/"+s.keyID("a"), ""); !k.Unreadable || k.Policy != nil {
		t.Fatalf("%+v", k)
	}
}

func TestAdminReachesOwnersFromBeforeTheRules(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	s.addAdmin()
	key, err := s.CreateAPIKey(t.Context(), "two words", "")
	if err != nil {
		t.Fatal(err)
	}
	s.keys["old"] = key
	id := s.make("old", `{}`)
	if l := admIn[[]proto.AdminKey](s, 200, "GET", "/admin/v1/owners/two%20words/keys", ""); len(l) != 1 {
		t.Fatalf("%+v", l)
	}
	admIn[proto.NewKey](s, 201, "POST", "/admin/v1/owners/two%20words/keys", `{}`)
	if l := admIn[[]proto.Sandbox](s, 200, "GET", "/v1/sandboxes", "", proto.HeaderOwner+": two%20words"); len(l) != 1 || l[0].ID != id {
		t.Fatalf("%+v", l)
	}
}

func TestAdminSecrets(t *testing.T) {
	var log strings.Builder
	s, _ := policyServer(t, store.NewMemory(), nil)
	s.log = slog.New(slog.NewTextHandler(&log, nil))
	s.addAdmin()
	const path, value = "/admin/v1/owners/a/secrets", "canary-value-1"
	seen := ""
	put := func(code int, name, body string) proto.AdminSecret {
		t.Helper()
		rec := s.adm("PUT", path+"/"+name, body)
		seen += rec.Body.String()
		if rec.Code != code {
			t.Fatalf("PUT %s %s: %d %s, want %d", name, body, rec.Code, rec.Body, code)
		}
		var sec proto.AdminSecret
		json.Unmarshal(rec.Body.Bytes(), &sec)
		return sec
	}
	const body = `{"bindings":[{"domain":"api.example.com","header":"Authorization","format":"bearer"}],"env":["K"],"value":"` + value + `"`
	sec := put(201, "api", body+`,"if_version":0}`)
	if sec.Version != 1 || sec.Placeholder != DefaultPlaceholder || len(sec.Bindings) != 1 || sec.Bindings[0].Format != FormatBearer {
		t.Fatalf("%+v", sec)
	}
	put(409, "api", body+`,"if_version":0}`)
	put(200, "api", body+`}`)
	put(200, "api/value", `{"value":"canary-value-2","if_version":2}`)
	put(409, "api/value", `{"value":"canary-value-3","if_version":2}`)
	if sec = put(200, "api/value", `{"value":"canary-value-4"}`); sec.Version != 4 || len(sec.Env) != 1 {
		t.Fatalf("%+v", sec)
	}
	put(404, "none/value", `{"value":"canary-value-5"}`)
	put(400, "api/value", `{"value":""}`)
	put(400, "api/value", `{"value":"Bearer canary-value-6"}`)
	put(400, "api/value", `{"value":"canary-value-7\n"}`)
	put(400, "big", `{"provider":"openai","value":"`+strings.Repeat("canary-value", 6000)+`"}`)
	put(400, "x", `{"value":"canary-value-8"}`)
	put(400, "x", `{"provider":"nobody","value":"canary-value-9"}`)
	put(400, "x", `{"provider":"openai","env":["X"],"value":"canary-value-9"}`)
	put(400, "-bad", `{"provider":"openai","value":"canary-value-9"}`)
	if sec = put(201, "claude", `{"provider":"claude","value":"sk-ant-oat01-canary-value"}`); sec.Env[0] != "CLAUDE_CODE_OAUTH_TOKEN" {
		t.Fatalf("%+v", sec)
	}

	// A sandbox gets the value that the last write gave.
	id := s.make("a", `{"egress":{"credentials":[{"secret":"api"}]}}`)
	row, err := s.cfg.Store.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if p := s.openPolicy(row); len(p.Credentials) != 1 || p.Credentials[0].Value != "Bearer canary-value-4" {
		t.Fatal("the sandbox doesn't have the last value")
	}

	s.addKey("ci", &proto.KeyPolicy{Secrets: []string{"api"}}, "")
	s.admCode(409, proto.CodeSecretInUse, "DELETE", path+"/api", "")
	s.admCode(404, "not_found", "DELETE", "/admin/v1/owners/b/secrets/api", "")
	s.admCode(404, "not_found", "GET", "/admin/v1/owners/b/secrets/api", "")
	seen += s.adm("GET", path, "").Body.String() + s.adm("GET", path+"/api", "").Body.String()
	admIn[any](s, 204, "DELETE", path+"/api?force=true", "")
	admIn[any](s, 204, "DELETE", path+"/claude", "")
	s.admCode(404, "not_found", "DELETE", path+"/api?force=true", "")

	if strings.Contains(seen+log.String(), "canary") {
		t.Fatalf("a value came out:\n%s\n%s", seen, log.String())
	}

	// One of another cluster is there, and nothing it says is trusted.
	alien, err := SealSecret("other", "a", "alien", SecretProviders["openai"], "v")
	if err == nil {
		err = s.cfg.Store.PutSecret(t.Context(), alien)
	}
	if err != nil {
		t.Fatal(err)
	}
	if sec := admIn[proto.AdminSecret](s, 200, "GET", path+"/alien", ""); !sec.Unreadable || len(sec.Bindings) != 0 {
		t.Fatalf("%+v", sec)
	}
	s.admCode(409, "conflict", "PUT", path+"/alien/value", `{"value":"v"}`)
}

func TestAdminNodes(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	s.addAdmin()
	s.make("a", `{}`)
	node := admIn[proto.AdminNode](s, 200, "GET", "/admin/v1/nodes/n1", "")
	if node.State != proto.NodeReady || node.Sandboxes != 1 || node.Cordoned {
		t.Fatalf("%+v", node)
	}
	s.admCode(404, "not_found", "GET", "/admin/v1/nodes/none", "")
	if node = admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/nodes/n1", `{"cordoned":true}`); !node.Cordoned {
		t.Fatalf("%+v", node)
	}
	id := s.firstSandbox(t)
	s.want(503, "a", "POST", "/v1/sandboxes", `{}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/fork", ``)
	s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":2}`)
	s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
	admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/nodes/n1", `{"cordoned":false}`)
	s.make("a", `{}`)

	admIn[proto.AdminNode](s, 202, "POST", "/admin/v1/nodes/n1/rotate", "")
	if n, err := s.cfg.Store.GetNode(t.Context(), "n1"); err != nil || !n.TokenRotate {
		t.Fatalf("%+v %v", n, err)
	}
	s.admCode(409, proto.CodeNodeInUse, "POST", "/admin/v1/nodes/n1/revoke", "")
	if node = admIn[proto.AdminNode](s, 200, "POST", "/admin/v1/nodes/n1/revoke?force=true", ""); node.State != proto.NodeRevoked {
		t.Fatalf("%+v", node)
	}
	s.admCode(409, "conflict", "POST", "/admin/v1/nodes/n1/rotate", "")
	if l := admIn[[]proto.AdminNode](s, 200, "GET", "/admin/v1/nodes", ""); len(l) != 1 || l[0].State != proto.NodeRevoked {
		t.Fatalf("%+v", l)
	}
}

// firstSandbox is the id of a sandbox that owner a has already.
func (s *testServer) firstSandbox(t *testing.T) string {
	t.Helper()
	l, err := s.cfg.Store.ListSandboxes(t.Context(), "a")
	if err != nil || len(l) == 0 {
		t.Fatal(l, err)
	}
	return l[0].ID
}

func TestAdminJoinTokens(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addAdmin()
	made := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/join-tokens", "")
	if made.ExpiresAt == nil || made.ExpiresAt.Sub(made.CreatedAt) != 24*time.Hour || made.MaxUses != 0 {
		t.Fatalf("%+v", made)
	}
	join := func(token string) int {
		req := httptest.NewRequestWithContext(t.Context(), "POST", "http://api.test.local/internal/v1/nodes/register", strings.NewReader(`{"id":"new","runtime":"local"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if code := join(made.Token); code != 200 {
		t.Fatalf("%d", code)
	}
	if n := admIn[proto.AdminNode](s, 200, "GET", "/admin/v1/nodes/new", ""); n.State != proto.NodeReady {
		t.Fatalf("%+v", n)
	}
	admIn[any](s, 204, "DELETE", "/admin/v1/join-tokens/"+made.ID, "")
	if code := join(made.Token); code != 401 && code != 409 {
		t.Fatalf("a revoked join token: %d", code)
	}
	l := admIn[[]proto.JoinToken](s, 200, "GET", "/admin/v1/join-tokens", "")
	if len(l) != 1 || l[0].Uses != 1 || l[0].RevokedAt == nil {
		t.Fatalf("%+v", l)
	}
	if forever := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/join-tokens", `{"ttl_sec":0,"max_uses":2}`); forever.ExpiresAt != nil || forever.MaxUses != 2 {
		t.Fatalf("%+v", forever)
	}
	s.admCode(400, "invalid_request", "POST", "/admin/v1/join-tokens", `{"ttl_sec":-1}`)
	s.admCode(400, "invalid_request", "POST", "/admin/v1/join-tokens", `{"max_uses":-1}`)
	s.admCode(404, "not_found", "DELETE", "/admin/v1/join-tokens/none", "")
}

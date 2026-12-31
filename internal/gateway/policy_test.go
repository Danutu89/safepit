package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// policyNode is a node that starts whatever it is asked to and remembers the
// policies and the limits it was given.
type policyNode struct {
	mu      sync.Mutex
	egress  map[string]*proto.EgressPolicy // by sandbox id
	idle    map[string]proto.IdleLimits
	held    []proto.NodeSandbox // what it lists
	expire  int                 // status of its answer to expire-idle; 0 = 204
	expired []string            // what it was asked to expire: "id seconds"
	pushes  int
	onPush  func(n int, w http.ResponseWriter) bool // true = it answered
	created int
	last    proto.NodeCreateRequest
}

func (n *policyNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	path, _ := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	id, op := parts[0], parts[len(parts)-1]
	switch {
	case r.Method == http.MethodGet && path == "":
		writeJSON(w, http.StatusOK, n.held)
		return
	case op == "expire-idle":
		var req proto.NodeExpireIdleRequest
		json.NewDecoder(r.Body).Decode(&req)
		n.expired = append(n.expired, id+" "+strconv.Itoa(req.IdleSec))
		if n.expire != 0 {
			writeJSON(w, n.expire, map[string]string{"error": "no"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodGet && op == id:
		for _, ns := range n.held {
			if ns.ID == id {
				writeJSON(w, http.StatusOK, ns)
				return
			}
		}
	case r.Method == http.MethodPost && path == "":
		var req proto.NodeCreateRequest
		json.NewDecoder(r.Body).Decode(&req)
		n.egress[req.ID], n.idle[req.ID] = req.Egress, req.IdleLimits
		n.last = req
		n.created++
	case op == "fork":
		var req proto.NodeForkRequest
		json.NewDecoder(r.Body).Decode(&req)
		n.egress[req.NewID], n.idle[req.NewID] = req.Egress, req.IdleLimits
		n.created++
	case op == "egress":
		var p proto.EgressPolicy
		json.NewDecoder(r.Body).Decode(&p)
		n.pushes++
		if n.onPush != nil && n.onPush(n.pushes, w) {
			return
		}
		n.egress[id] = &p
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning, Runtime: "local"})
}

func (n *policyNode) policy(id string) *proto.EgressPolicy {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.egress[id]
}

// policyServer is a gateway with one node and an admin key, "a".
func policyServer(t *testing.T, st store.Store, mod func(*Config)) (*testServer, *policyNode) {
	t.Helper()
	ctx := t.Context()
	s := newTestServer(t, st, mod)
	// Without its token the gateway drops the connection within a second (syncNodes).
	if err := st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready", Capacity: 100, TokenHash: store.HashKey("tok"), LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	node := &policyNode{egress: map[string]*proto.EgressPolicy{}, idle: map[string]proto.IdleLimits{}}
	ts := httptest.NewServer(node)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	return s, node
}

// addKey makes a key of owner "a" that call knows as name; with a sandboxID, a
// token bound to it, made with the key "a".
func (s *testServer) addKey(name string, p *proto.KeyPolicy, sandboxID string) {
	s.t.Helper()
	policy, err := EncodeKeyPolicy(p)
	if err != nil {
		s.t.Fatal(err)
	}
	key, parent := "sp_test_key_"+name, ""
	if sandboxID != "" {
		parent = s.keyID("a")
	}
	if err := s.cfg.Store.CreateAPIKey(s.t.Context(), store.APIKey{
		ID: "key" + name, OwnerID: "a", Name: name, Hash: store.HashKey(key), Prefix: "sp_test", Policy: policy, SandboxID: sandboxID, ParentID: parent,
	}); err != nil {
		s.t.Fatal(err)
	}
	s.keys[name] = key
}

func (s *testServer) want(code int, key, method, path, body string) string {
	s.t.Helper()
	rec := s.call(s.t.Context(), key, method, path, body)
	if rec.Code != code {
		s.t.Fatalf("%s %s %s as %s: %d %s, want %d", method, path, body, key, rec.Code, rec.Body, code)
	}
	return rec.Body.String()
}

func (s *testServer) make(key, body string) string {
	s.t.Helper()
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, key, "POST", "/v1/sandboxes", body)), &sb); err != nil {
		s.t.Fatal(err)
	}
	return sb.ID
}

func allow(d ...string) *proto.EgressPolicy { return &proto.EgressPolicy{AllowDomains: d} }

func TestKeyPolicyEncoding(t *testing.T) {
	if got, err := EncodeKeyPolicy(nil); got != "" || err != nil {
		t.Errorf("no policy: %q %v", got, err)
	}
	if p, err := ParseKeyPolicy(""); p != nil || err != nil {
		t.Errorf("no policy: %v %v", p, err)
	}
	enc, err := EncodeKeyPolicy(&proto.KeyPolicy{}) // restricted, with no limits
	if err != nil {
		t.Fatal(err)
	}
	if p, err := ParseKeyPolicy(enc); p == nil || err != nil {
		t.Errorf("an empty policy is still one: %v %v", p, err)
	}
	for name, p := range map[string]*proto.KeyPolicy{
		"negative":    {MaxConcurrent: -1},
		"too long":    {MaxTTLSec: maxTimeoutSec + 1},
		"pause late":  {IdlePauseSec: 61, IdleDeleteSec: 60},
		"url":         {Egress: allow("https://github.com")},
		"secret name": {Secrets: []string{"a b"}},
		"twice":       {Secrets: []string{"a", "a"}},
		"credentials": {Egress: &proto.EgressPolicy{Credentials: []proto.Credential{{Domain: "x.org"}}}},
	} {
		if _, err := EncodeKeyPolicy(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, bad := range []string{"null", "{", "[]", `{"max_concurrent":"2"}`, `{"max_concurrent":-1}`, `{"max_pets":2}`, `{}{}`, " "} {
		if p, err := ParseKeyPolicy(bad); err == nil {
			t.Errorf("ParseKeyPolicy(%q) = %+v", bad, p)
		}
	}
}

// A key whose policy can't be read, and one bound to a sandbox, open nothing.
func TestKeyThatOpensNothing(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	id := s.make("a", `{}`)
	s.addKey("bound", nil, id)
	s.addKey("broken", &proto.KeyPolicy{}, "")
	if err := st.SetAPIKeyPolicy(t.Context(), "keybroken", `{"max_pets":1}`); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"bound", "broken"} {
		s.want(http.StatusForbidden, key, "GET", "/v1/sandboxes", "")
		s.want(http.StatusForbidden, key, "GET", "/v1/sandboxes/"+id, "")
		s.want(http.StatusForbidden, key, "POST", "/v1/sandboxes", `{}`)
	}
}

func TestRestrictedKeySeesOnlyItsSandboxes(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	s.addKey("one", &proto.KeyPolicy{}, "")
	s.addKey("two", &proto.KeyPolicy{}, "")
	admin, one := s.make("a", `{}`), s.make("one", `{}`)

	for _, id := range []string{admin, one} {
		for _, req := range [][2]string{
			{"GET", ""}, {"DELETE", ""}, {"POST", "/pause"}, {"POST", "/resume"}, {"POST", "/fork"},
			{"POST", "/rebuild"}, {"PATCH", ""}, {"GET", "/procs/1/log"}, {"GET", "/egress"}, {"PUT", "/egress"}, {"PATCH", "/egress"}, {"GET", "/preview/80"},
			{"POST", "/exec"}, {"GET", "/status"}, {"GET", "/files?path=/a"}, {"PUT", "/files?path=/a"},
			{"DELETE", "/files?path=/a"}, {"GET", "/files/list"}, {"GET", "/procs"}, {"POST", "/procs/1/kill"},
		} {
			s.want(http.StatusNotFound, "two", req[0], "/v1/sandboxes/"+id+req[1], "{}")
		}
		s.want(http.StatusNotFound, "two", "POST", "/mcp/"+id, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	}
	count := func(key string) int {
		var list []proto.Sandbox
		if err := json.Unmarshal([]byte(s.want(http.StatusOK, key, "GET", "/v1/sandboxes", "")), &list); err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if a, o, w := count("a"), count("one"), count("two"); a != 2 || o != 1 || w != 0 {
		t.Errorf("listed: admin %d, one %d, two %d; want 2, 1, 0", a, o, w)
	}
	s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+one, "") // the owner's other keys do
	s.want(http.StatusOK, "one", "GET", "/v1/sandboxes/"+one, "")
}

func TestCreateWithinKeyPolicy(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), func(c *Config) { c.DefaultEgress = allow("default.org") })
	yes := true
	s.addKey("k", &proto.KeyPolicy{Egress: &proto.EgressPolicy{AllowDomains: []string{"*.x.org", "y.org"}, BlockPrivate: &yes}}, "")
	s.addKey("plain", &proto.KeyPolicy{}, "") // the server's default is its limit

	domains := func(id string) string { return strings.Join(node.policy(id).AllowDomains, " ") }
	if id := s.make("k", `{}`); domains(id) != "*.x.org y.org" {
		t.Errorf("inherited %q", domains(id))
	}
	id := s.make("k", `{"egress":{"allow_domains":["a.x.org"]}}`)
	if domains(id) != "a.x.org" {
		t.Errorf("asked for less, got %q", domains(id))
	}
	if p := node.policy(id); p.BlockPrivate == nil || !*p.BlockPrivate {
		t.Error("private addresses not blocked, though the key says so")
	}
	if id := s.make("plain", `{}`); domains(id) != "default.org" {
		t.Errorf("inherited %q", domains(id))
	}

	before := node.created
	for _, body := range []string{
		`{"egress":{"allow_domains":["*"]}}`,
		`{"egress":{"allow_domains":["a.x.org","evil.com"]}}`,
		`{"egress":{"allow_domains":["*.y.org"]}}`,
		`{"egress":{"allow_domains":["y.org"],"block_private":false}}`,
		`{"egress":{"allow_domains":["y.org"],"credentials":[{"domain":"y.org","header":"X","value":"v"}]}}`,
	} {
		s.want(http.StatusForbidden, "k", "POST", "/v1/sandboxes", body)
	}
	s.want(http.StatusForbidden, "plain", "POST", "/v1/sandboxes", `{"egress":{"allow_domains":["y.org"]}}`)
	s.want(http.StatusBadRequest, "k", "POST", "/v1/sandboxes", `{"egress":{"allow_domains":["https://y.org"]}}`)
	if node.created != before {
		t.Error("the node was asked to start a refused sandbox")
	}
	if list, _ := s.cfg.Store.ListSandboxes(t.Context(), "a"); len(list) != 3 {
		t.Errorf("%d records, want 3", len(list))
	}
	s.make("a", `{"egress":{"allow_domains":["*"]}}`) // no policy, no limit
}

func TestForkWithinKeyPolicy(t *testing.T) {
	st := store.NewMemory()
	s, node := policyServer(t, st, nil)
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org", "y.org")}, "")
	id := s.make("k", `{"egress":{"allow_domains":["x.org"]}}`)
	fork := func(key string) proto.Sandbox {
		t.Helper()
		var sb proto.Sandbox
		json.Unmarshal([]byte(s.want(http.StatusCreated, key, "POST", "/v1/sandboxes/"+id+"/fork", `{}`)), &sb)
		return sb
	}
	child := fork("k")
	if p := node.policy(child.ID); p == nil || !slices.Equal(p.AllowDomains, []string{"x.org"}) {
		t.Errorf("fork got %+v, want its source's policy", p)
	}
	s.want(http.StatusOK, "k", "GET", "/v1/sandboxes/"+child.ID, "") // it is the key's own

	// The operator gives this one more: a copy would carry it away.
	s.want(http.StatusNoContent, "a", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["z.org"]}`)
	s.want(http.StatusForbidden, "k", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
	byAdmin := fork("a")
	s.want(http.StatusNotFound, "k", "GET", "/v1/sandboxes/"+byAdmin.ID, "")

	// A sandbox from before policies were recorded: the node copies its own.
	if err := st.SetSandboxEgress(t.Context(), id, ""); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusForbidden, "k", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
	if p := node.policy(fork("a").ID); p != nil {
		t.Errorf("the gateway made up a policy: %+v", p)
	}
}

func TestEgressReadAndPatch(t *testing.T) {
	st := store.NewMemory()
	s, node := policyServer(t, st, nil)
	const value = "very-private-value"
	id := s.make("a", `{"egress":{"allow_domains":["x.org"],"credentials":[{"domain":"x.org","header":"X-Key","value":"`+value+`"}]}}`)
	url := "/v1/sandboxes/" + id + "/egress"

	rec, err := st.GetSandbox(t.Context(), id)
	if err != nil || rec.EgressPolicy == "" || strings.Contains(rec.EgressPolicy, value) {
		t.Fatalf("stored policy %q, %v: want it there, the value encrypted", rec.EgressPolicy, err)
	}
	want := `{"allow_domains":["x.org"],"credentials":[{"domain":"x.org","header":"X-Key"}],"intercept_tls":true}`
	if got := strings.TrimSpace(s.want(http.StatusOK, "a", "GET", url, "")); got != want {
		t.Errorf("GET = %s, want %s", got, want)
	}

	want = `{"allow_domains":["y.org"],"credentials":[{"domain":"x.org","header":"X-Key"}],"intercept_tls":true}`
	if got := strings.TrimSpace(s.want(http.StatusOK, "a", "PATCH", url, `{"allow_domains":["y.org"]}`)); got != want {
		t.Errorf("PATCH = %s, want %s", got, want)
	}
	if p := node.policy(id); len(p.Credentials) != 1 || p.Credentials[0].Value != value || p.AllowDomains[0] != "y.org" {
		t.Errorf("node has %+v: the credential should have stayed", p)
	}
	// A credential replaced by one without a value doesn't get the old one.
	s.want(http.StatusOK, "a", "PATCH", url, `{"credentials":[{"domain":"evil.com","header":"X-Key"}]}`)
	if p := node.policy(id); len(p.Credentials) != 1 || p.Credentials[0].Value != "" {
		t.Errorf("node has %+v", p)
	}
	s.want(http.StatusBadRequest, "a", "PATCH", url, `{}`)
	s.want(http.StatusBadRequest, "a", "PATCH", url, `{"allow_domains":1}`)

	s.want(http.StatusNoContent, "a", "PUT", url, `{}`)
	if got := strings.TrimSpace(s.want(http.StatusOK, "a", "GET", url, "")); got != `{"allow_domains":[],"credentials":[]}` {
		t.Errorf("GET after an empty PUT = %s", got)
	}

	// Not on record: only a whole policy can be set.
	st.SetSandboxEgress(t.Context(), id, "")
	s.want(http.StatusConflict, "a", "GET", url, "")
	s.want(http.StatusConflict, "a", "PATCH", url, `{"allow_domains":["y.org"]}`)
	s.want(http.StatusNoContent, "a", "PUT", url, `{"allow_domains":["y.org"]}`)
	s.want(http.StatusOK, "a", "GET", url, "")
}

// The policy can be read while the node is away.
func TestEgressReadWithoutNode(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	id := s.make("a", `{}`)
	s.nodes.put(newNodeConn("n1", "tok", "http://127.0.0.1:1"))
	s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+id+"/egress", "")
	before, _ := s.cfg.Store.GetSandbox(t.Context(), id)
	if rec := s.call(t.Context(), "a", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["*"]}`); rec.Code < 500 {
		t.Errorf("PUT = %d", rec.Code)
	}
	if after, _ := s.cfg.Store.GetSandbox(t.Context(), id); after.EgressPolicy != before.EgressPolicy {
		t.Errorf("record says %s, the node never heard of it", after.EgressPolicy)
	}
}

// Credentials sealed with another secret are not half a policy.
func TestEgressSealedWithAnotherKey(t *testing.T) {
	st := store.NewMemory()
	s1, _ := policyServer(t, st, func(c *Config) { c.PolicyKey = "one" })
	id := s1.make("a", `{"egress":{"credentials":[{"domain":"x.org","header":"X","value":"v"}]}}`)
	sb, _ := st.GetSandbox(t.Context(), id)
	same := newTestServer(t, st, func(c *Config) { c.PolicyKey = "one" })
	if p := same.openPolicy(sb); p == nil || p.Credentials[0].Value != "v" {
		t.Errorf("another replica reads %+v", p)
	}
	other := newTestServer(t, st, func(c *Config) { c.PolicyKey = "two" })
	if p := other.openPolicy(sb); p != nil {
		t.Errorf("read with the wrong key: %+v", p)
	}
}

func TestRestrictedKeyOnlyNarrowsLive(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org", "y.org")}, "")
	id := s.make("k", `{}`)
	url := "/v1/sandboxes/" + id + "/egress"
	for _, m := range []string{"PUT", "PATCH"} {
		s.want(http.StatusForbidden, "k", m, url, `{"allow_domains":["x.org","evil.com"]}`)
		s.want(http.StatusForbidden, "k", m, url, `{"allow_domains":["x.org"],"block_private":false}`)
		s.want(http.StatusForbidden, "k", m, url, `{"allow_domains":["x.org"],"credentials":[{"domain":"x.org","header":"X","value":"v"}]}`)
	}
	if node.pushes != 0 {
		t.Error("a refused policy got to the node")
	}
	s.want(http.StatusOK, "k", "PATCH", url, `{"allow_domains":["x.org"]}`)
	// What it gave up it can't take back, even though its key allows it.
	s.want(http.StatusForbidden, "k", "PUT", url, `{"allow_domains":["x.org","y.org"]}`)
	s.want(http.StatusNoContent, "a", "PUT", url, `{"allow_domains":["x.org","y.org"]}`)
	s.want(http.StatusNoContent, "k", "PUT", url, `{"allow_domains":["y.org"]}`)
}

// A change the node did not take is undone: on the record always, on the node
// when it may have taken it after all.
func TestEgressChangeUndone(t *testing.T) {
	for name, tc := range map[string]struct {
		fail   func(w http.ResponseWriter)
		pushes int
	}{
		"refused": {func(w http.ResponseWriter) { writeJSON(w, http.StatusConflict, proto.Error{Error: "no"}) }, 1},
		"no answer": {func(w http.ResponseWriter) {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				c.Close()
			}
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			st := store.NewMemory()
			s, node := policyServer(t, st, nil)
			id := s.make("a", `{"egress":{"allow_domains":["x.org"]}}`)
			before, _ := st.GetSandbox(t.Context(), id)
			node.onPush = func(n int, w http.ResponseWriter) bool {
				if n == 1 {
					tc.fail(w)
				}
				return n == 1
			}
			if rec := s.call(t.Context(), "a", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["*"]}`); rec.Code < 400 {
				t.Fatalf("PUT = %d", rec.Code)
			}
			if after, _ := st.GetSandbox(t.Context(), id); after.EgressPolicy != before.EgressPolicy {
				t.Errorf("record says %s, want %s", after.EgressPolicy, before.EgressPolicy)
			}
			if p := node.policy(id); node.pushes != tc.pushes || p.AllowDomains[0] != "x.org" {
				t.Errorf("node has %v after %d pushes, want x.org after %d", p.AllowDomains, node.pushes, tc.pushes)
			}
			s.want(http.StatusNoContent, "a", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["y.org"]}`) // the lock is free
		})
	}
}

// Changes made at once on two replicas leave the record and the node agreeing.
func TestEgressChangesTakeTurns(t *testing.T) {
	st := store.NewMemory()
	s1, node := policyServer(t, st, func(c *Config) { c.PolicyKey = "k" })
	s2 := newTestServer(t, st, func(c *Config) { c.PolicyKey = "k" })
	nc, err := s1.resolveNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	s2.nodes.put(newNodeConn("n1", "tok", nc.base))
	id := s1.make("a", `{}`)
	var wg sync.WaitGroup
	for i := range 8 {
		s := []*testServer{s1, s2}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := `{"allow_domains":["h` + strconv.Itoa(i) + `.org"]}`
			if rec := s.call(context.Background(), "a", "PUT", "/v1/sandboxes/"+id+"/egress", body); rec.Code != http.StatusNoContent {
				t.Errorf("PUT = %d %s", rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	sb, _ := st.GetSandbox(t.Context(), id)
	if rec, live := s1.openPolicy(sb), node.policy(id); !slices.Equal(rec.AllowDomains, live.AllowDomains) {
		t.Errorf("record %v, node %v", rec.AllowDomains, live.AllowDomains)
	}
}

// noQuotaStore hides CreateSandboxWithQuota.
type noQuotaStore struct{ store.Store }

func TestMaxConcurrentPerKey(t *testing.T) {
	for name, st := range map[string]store.Store{"in the store": store.NewMemory(), "fallback": noQuotaStore{store.NewMemory()}} {
		t.Run(name, func(t *testing.T) {
			s, _ := policyServer(t, st, nil)
			s.addKey("k", &proto.KeyPolicy{MaxConcurrent: 2}, "")
			s.addKey("other", &proto.KeyPolicy{MaxConcurrent: 1}, "")
			s.make("a", `{}`)
			first := s.make("k", `{}`)
			s.want(http.StatusCreated, "k", "POST", "/v1/sandboxes/"+first+"/fork", `{}`)
			s.want(http.StatusTooManyRequests, "k", "POST", "/v1/sandboxes", `{}`)
			s.want(http.StatusTooManyRequests, "k", "POST", "/v1/sandboxes/"+first+"/fork", `{}`)
			s.make("other", `{}`)
			s.make("a", `{}`)
			s.want(http.StatusNoContent, "k", "DELETE", "/v1/sandboxes/"+first, "")
			s.make("k", `{}`)
		})
	}
}

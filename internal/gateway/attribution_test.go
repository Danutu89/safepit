package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestClientOfAUserAgent(t *testing.T) {
	for ua, want := range map[string]proto.ClientInfo{
		"sp/0.2.0":                      {Kind: proto.ClientCLI, Name: "sp", Version: "0.2.0"},
		"safepit-sdk-ts/0.2.0":          {Kind: proto.ClientSDK, Name: "safepit-sdk-ts", Version: "0.2.0"},
		"safepit-sdk-py/0.2.0rc1":       {Kind: proto.ClientSDK, Name: "safepit-sdk-py", Version: "0.2.0rc1"},
		"curl/8.7.1":                    {Kind: proto.ClientOther, Name: "curl", Version: "8.7.1"},
		"my-app (linux) sp/1":           {Kind: proto.ClientOther, Name: "my-app"},
		" Go-http-client/1.1 ":          {Kind: proto.ClientOther, Name: "Go-http-client", Version: "1.1"},
		"a\x1b[31mb/1\x00":              {Kind: proto.ClientOther, Name: "a[31mb", Version: "1"},
		strings.Repeat("x", 500) + "/1": {Kind: proto.ClientOther, Name: strings.Repeat("x", 100), Version: "1"},
	} {
		if got := clientOf(ua); got == nil || *got != want {
			t.Errorf("%q: %+v, want %+v", ua, got, want)
		}
	}
	for _, ua := range []string{"", "  ", "/1", "(compatible)", "\xff\xfe"} {
		if got := clientOf(ua); got != nil {
			t.Errorf("%q: %+v", ua, got)
		}
	}
}

// keyOf is key as the admin API shows it.
func (s *testServer) keyOf(owner, name string) proto.AdminKey {
	s.t.Helper()
	return admIn[proto.AdminKey](s, 200, "GET", "/admin/v1/owners/"+owner+"/keys/"+s.keyID(name), "")
}

func TestLastUseOfAKey(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	s.addAdmin()
	s.addKey("k", &proto.KeyPolicy{}, "")
	if got := s.keyOf("a", "k"); got.LastUsed != nil {
		t.Fatalf("used before it was: %+v", got.LastUsed)
	}
	before := time.Now()
	s.callWith("k", "GET", "/v1/sandboxes", "", map[string]string{"User-Agent": "sp/0.2.0"})
	use := s.keyOf("a", "k").LastUsed
	if use == nil || use.Client == nil || *use.Client != (proto.ClientInfo{Kind: "cli", Name: "sp", Version: "0.2.0"}) || use.At.Before(before.Add(-time.Millisecond)) {
		t.Fatalf("%+v", use)
	}
	// Within a minute nothing is written again.
	s.callWith("k", "GET", "/v1/sandboxes", "", map[string]string{"User-Agent": "curl/8"})
	if got := s.keyOf("a", "k").LastUsed; !got.At.Equal(use.At) || got.Client.Name != "sp" {
		t.Errorf("%+v", got)
	}
	long := time.Now().Add(-2 * keyTouch)
	if err := st.TouchAPIKey(t.Context(), s.keyID("k"), "", long, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := s.keyOf("a", "k").LastUsed; got.Client != nil || !got.At.Equal(long) {
		t.Errorf("%+v", got)
	}
	s.callWith("k", "GET", "/v1/sandboxes", "", map[string]string{"User-Agent": "curl/8"})
	if got := s.keyOf("a", "k").LastUsed; got.Client == nil || got.Client.Name != "curl" || got.At.Before(before.Add(-time.Millisecond)) {
		t.Errorf("%+v", got)
	}

	// A token for one sandbox has a use of its own, and one that is refused has none.
	s.addKey("other", nil, "")
	id := s.make("a", `{}`)
	s.addKey("bound", nil, id)
	s.want(http.StatusForbidden, "bound", "GET", "/v1/sandboxes", "")
	if got := s.keyOf("a", "bound").LastUsed; got != nil {
		t.Errorf("a refused request counts: %+v", got)
	}
	if got := s.keyOf("a", "other").LastUsed; got != nil {
		t.Errorf("nobody used it: %+v", got)
	}
}

// A key that a login has just used shows its first MCP call at once: whoever set up
// an agent waits for that one. The two in turns are still not written each time.
func TestMCPCallShowsAtOnce(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	s.addAdmin()
	cli := func() { s.callWith("a", "GET", "/v1/sandboxes", "", map[string]string{"User-Agent": "sp/0.2.0"}) }
	mcp := func() {
		t.Helper()
		if a := s.mcp("/mcp", mcpReq{method: "tools/list"}); a.status != http.StatusOK {
			t.Fatalf("%d %s", a.status, a.body)
		}
	}
	last := func(kind string) time.Time {
		t.Helper()
		use := s.keyOf("a", "a").LastUsed
		if use == nil || use.Client == nil || use.Client.Kind != kind {
			t.Fatalf("the last use is %+v, want one of %s", use, kind)
		}
		return use.At
	}
	cli()
	last(proto.ClientCLI)
	mcp()
	at := last(proto.ClientMCP)
	for range 3 {
		cli()
		mcp()
	}
	if got := last(proto.ClientMCP); !got.Equal(at) {
		t.Errorf("written again within a minute: %v, then %v", at, got)
	}
	// After that minute the others show again.
	if err := st.TouchAPIKey(t.Context(), s.keyID("a"), `{"kind":"mcp"}`, time.Now().Add(-2*keyTouch), time.Now()); err != nil {
		t.Fatal(err)
	}
	cli()
	last(proto.ClientCLI)
}

// The name of an MCP client, of the protocol of today and of the older ones,
// which say it only once.
func TestMCPClientIsKnown(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.addAdmin()
	bys := make(chan *proto.ExecBy, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/exec") {
			bys <- proto.ParseExecBy(r.Header.Get(proto.HeaderBy))
		}
		io.WriteString(w, "{}")
	}))
	nc, _ := s.nodes.get("n1")
	nc.learn(proto.NodeFeatures)
	s.addSandbox("sb1", "a")
	ran := func(q mcpReq) *proto.ExecBy {
		t.Helper()
		q.method, q.params = "tools/call", `{"name":"exec","arguments":{"command":"true"}}`
		if a := s.mcp("/mcp/sb1", q); a.status != http.StatusOK || a.Error != nil {
			t.Fatalf("%d %s", a.status, a.body)
		}
		by := <-bys
		if by == nil || by.KeyID != s.keyID("a") || by.Actor != "" {
			t.Fatalf("%+v", by)
		}
		return by
	}

	want := proto.ClientInfo{Kind: "mcp", Name: "claude-code", Version: "2.1.0"}
	meta := strings.TrimSuffix(mcpTestMeta, "}") + `,"io.modelcontextprotocol/clientInfo":{"name":"claude-code","version":"2.1.0","title":"x"}}`
	if by := ran(mcpReq{meta: meta}); by.Client == nil || *by.Client != want {
		t.Errorf("%+v", by.Client)
	}
	if use := s.keyOf("a", "a").LastUsed; use == nil || use.Client == nil || *use.Client != want {
		t.Errorf("the last use: %+v", use)
	}
	a := s.mcp("/mcp/sb1", mcpReq{method: "initialize", meta: "-", params: `{"protocolVersion":"2025-06-18","clientInfo":{"name":"claude-code","version":"2.1.0"}}`})
	session := a.header.Get("Mcp-Session-Id")
	if session == "" || strings.ContainsFunc(session, func(c rune) bool { return c <= ' ' || c > '~' }) {
		t.Fatalf("session id %q", session)
	}
	in := func(id string) *proto.ClientInfo {
		return ran(mcpReq{meta: "-", header: map[string]string{"Mcp-Session-Id": id}}).Client
	}
	if got := in(session); got == nil || *got != want {
		t.Errorf("in its session: %+v", got)
	}
	// Any other id is as good as none, and no error.
	nameless := proto.ClientInfo{Kind: "mcp"}
	forged := (&Server{mcpClientKey: "another"}).mcpSession(&want)
	for _, id := range []string{"", "gone", ".", session[1:], session + "x", forged} {
		if got := in(id); got == nil || *got != nameless {
			t.Errorf("session %q: %+v", id, got)
		}
	}
	if by := ran(mcpReq{}); by.Client == nil || *by.Client != nameless {
		t.Errorf("without a name: %+v", by.Client)
	}
}

func TestExecSaysWhoRanIt(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addAdmin()
	got := make(chan http.Header, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		io.WriteString(w, "{}")
	}))
	s.addSandbox("sb1", "a")
	run := func() http.Header {
		// A client can't say who it is in the words of the gateway.
		lie := proto.ExecBy{KeyID: "key_of_somebody"}.Header()
		s.callWith("a", "POST", "/v1/sandboxes/sb1/exec", `{"cmd":["true"]}`, map[string]string{"User-Agent": "sp/0.2.0", proto.HeaderBy: lie, proto.HeaderActor: "me"})
		return <-got
	}
	// An older node would pass it on to the sandbox.
	if h := run(); h.Get(proto.HeaderBy) != "" || h.Get(proto.HeaderActor) != "" {
		t.Errorf("an old node got %q", h)
	}
	nc, _ := s.nodes.get("n1")
	nc.learn([]string{proto.NodeFeatureStates})
	if h := run(); h.Get(proto.HeaderBy) != "" {
		t.Errorf("a node without the feature got %q", h)
	}
	nc.learn(proto.NodeFeatures)
	h := run()
	by := proto.ParseExecBy(h.Get(proto.HeaderBy))
	if by == nil || by.KeyID != s.keyID("a") || by.Actor != "" || by.Client == nil || by.Client.Kind != "cli" || h.Get(proto.HeaderActor) != "" {
		t.Errorf("%+v, headers %q", by, h)
	}
	if rec := s.adm("POST", "/v1/sandboxes/sb1/exec", `{"cmd":["true"]}`, proto.HeaderOwner+": a", proto.HeaderActor+": user_1", "User-Agent: my-service/3"); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	by = proto.ParseExecBy((<-got).Get(proto.HeaderBy))
	if j, _ := json.Marshal(by); string(j) != `{"client":{"kind":"other","name":"my-service","version":"3"},"actor":"user_1"}` {
		t.Errorf("through the admin API: %s", j)
	}
}

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// activityOf waits for n things that a key was used for, the newest first.
func (s *testServer) activityOf(owner, name, query string, n int) []proto.KeyActivity {
	s.t.Helper()
	var got []proto.KeyActivity
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		got = admIn[[]proto.KeyActivity](s, 200, "GET", "/admin/v1/owners/"+owner+"/keys/"+s.keyID(name)+"/activity"+query, "")
		if len(got) == n {
			return got
		}
		if time.Now().After(end) {
			s.t.Fatalf("%d, want %d: %+v", len(got), n, got)
		}
	}
}

// What a page shows while an agent is set up: the login, the agent, and each tool.
func TestKeyActivity(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	s.addAdmin()
	s.addKey("new", nil, "")
	if got := s.activityOf("a", "new", "", 0); got == nil {
		t.Error("null, want an empty list")
	}

	// Another command of sp is no login, and neither is what only says so.
	for _, ua := range []string{"sp/0.2.0", "curl/8 (login)", "sp/0.2.0 (login)"} {
		s.callWith("new", "GET", "/v1/sandboxes", "", map[string]string{"User-Agent": ua})
	}
	login := s.activityOf("a", "new", "", 1)[0]
	if c := login.Client; login.Type != proto.ActivityLogin || !login.OK || c == nil || *c != (proto.ClientInfo{Kind: "cli", Name: "sp", Version: "0.2.0"}) {
		t.Errorf("%+v", login)
	}

	auth := map[string]string{"Authorization": "Bearer " + s.keys["new"]}
	a := s.mcp("/mcp", mcpReq{method: "initialize", meta: "-", params: `{"protocolVersion":"2025-06-18","clientInfo":{"name":"claude-code","version":"2.1.0"}}`, header: auth})
	auth["Mcp-Session-Id"] = a.header.Get("Mcp-Session-Id")
	s.activityOf("a", "new", "", 2)
	call := func(tool, args string) mcpAnswer {
		t.Helper()
		a := s.mcp("/mcp", mcpReq{method: "tools/call", meta: "-", params: `{"name":"` + tool + `","arguments":` + args + `}`, header: auth})
		if a.status != http.StatusOK || a.Error != nil {
			t.Fatalf("%s: %d %s", tool, a.status, a.body)
		}
		return a
	}
	call("create_sandbox", `{}`)
	made := s.activityOf("a", "new", "", 3)[0]
	if !made.OK || made.Tool != "create_sandbox" || made.SandboxID == "" {
		t.Fatalf("%+v", made)
	}
	call("stop_sandbox", `{"sandbox_id":"`+made.SandboxID+`"}`)
	s.activityOf("a", "new", "", 4)
	call("exec", `{"sandbox_id":"`+made.SandboxID+`","command":"a secret"}`)
	all := s.activityOf("a", "new", "", 5)
	for i, want := range []proto.KeyActivity{
		{Type: "tool_call", Tool: "exec", SandboxID: made.SandboxID},
		{Type: "tool_call", Tool: "stop_sandbox", SandboxID: made.SandboxID, OK: true},
		{Type: "tool_call", Tool: "create_sandbox", SandboxID: made.SandboxID, OK: true},
		{Type: "connect", OK: true},
	} {
		got := all[i]
		if c := got.Client; c == nil || *c != (proto.ClientInfo{Kind: "mcp", Name: "claude-code", Version: "2.1.0"}) || got.ID == "" || time.Since(got.At) > time.Minute {
			t.Errorf("%d: %+v", i, got)
		}
		got.ID, got.At, got.Client = "", time.Time{}, nil
		if got != want {
			t.Errorf("%d: %+v, want %+v", i, got, want)
		}
	}

	// A part of it. A tool that isn't there was not called.
	s.mcp("/mcp", mcpReq{method: "tools/call", meta: "-", params: `{"name":"rm","arguments":{}}`, header: auth})
	s.activityOf("a", "new", "?limit=2", 2)
	s.activityOf("a", "new", "?since="+login.At.Format(time.RFC3339Nano), 4)
	path := "/admin/v1/owners/a/keys/" + s.keyID("new") + "/activity"
	for _, bad := range []string{"?limit=0", "?limit=201", "?limit=x", "?since=yesterday"} {
		if rec := s.adm("GET", path+bad, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", bad, rec.Code, rec.Body)
		}
	}
	// Of another owner, and with the key itself.
	if rec := s.adm("GET", strings.Replace(path, "/a/", "/b/", 1), ""); rec.Code != http.StatusNotFound {
		t.Errorf("another owner: %d %s", rec.Code, rec.Body)
	}
	s.want(http.StatusNotFound, "new", "GET", path, "")
	s.activityOf("a", "a", "", 0)
}

// What comes with a token for one sandbox is also that of the key behind it.
func TestKeyActivityOfABoundToken(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addAdmin()
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") }))
	s.addSandbox("sb1", "a")
	s.addKey("bound", nil, "sb1")
	header := map[string]string{"Authorization": "Bearer " + s.keys["bound"]}
	if a := s.mcp("/mcp/sb1", mcpReq{method: "tools/call", params: `{"name":"exec","arguments":{"command":"true"}}`, header: header}); a.status != http.StatusOK {
		t.Fatalf("%d %s", a.status, a.body)
	}
	got := s.activityOf("a", "bound", "", 1)[0]
	if got.Tool != "exec" || got.SandboxID != "sb1" || got.TokenID != s.keyID("bound") {
		t.Errorf("%+v", got)
	}
	k, err := s.cfg.Store.GetAPIKey(t.Context(), s.keyID("bound"))
	if err != nil {
		t.Fatal(err)
	}
	if k.ParentID == "" {
		t.Fatal("the token has no key behind it")
	}
	if of := admIn[[]proto.KeyActivity](s, 200, "GET", "/admin/v1/owners/a/keys/"+k.ParentID+"/activity", ""); len(of) != 1 || of[0].ID != got.ID {
		t.Errorf("of the key: %+v", of)
	}
}

// stuckStore doesn't answer until it is let go.
type stuckStore struct {
	store.Store
	in, letGo chan struct{}
}

func (s *stuckStore) AddKeyActivity(ctx context.Context, as []store.KeyActivity) error {
	s.in <- struct{}{}
	<-s.letGo
	return s.Store.AddKeyActivity(ctx, as)
}

// No agent waits for what is written about it, and without an admin token nothing is.
func TestKeyActivityDelaysNobody(t *testing.T) {
	st := &stuckStore{Store: store.NewMemory(), in: make(chan struct{}, 10), letGo: make(chan struct{})}
	s := newTestServer(t, st, nil)
	list := func() {
		t.Helper()
		if a := s.mcp("/mcp", mcpReq{method: "tools/call", params: `{"name":"list_sandboxes","arguments":{}}`}); a.status != http.StatusOK || a.Error != nil {
			t.Fatalf("%d %s", a.status, a.body)
		}
	}
	list()
	s.addAdmin()
	s.eventsMu.Lock()
	s.eventsAsked = time.Time{}
	s.eventsMu.Unlock()
	list()
	<-st.in
	as := httptest.NewRequest("POST", "/mcp", nil)
	as = as.WithContext(context.WithValue(t.Context(), callerKey, caller{owner: "a", keyID: s.keyID("a"), tokenID: s.keyID("a")}))
	for range maxActivityWaiting + 5 {
		s.active(as, proto.KeyActivity{Type: proto.ActivityToolCall})
	}
	list()
	close(st.letGo)
	s.activityOf("a", "a", "?limit=200", maxActivityPage)
	<-st.in // all that waited, at once
	got, err := st.ListKeyActivity(t.Context(), s.keyID("a"), "", time.Now().Add(-time.Hour), 2*maxActivityWaiting)
	if err != nil || len(got) != 1+maxActivityWaiting {
		t.Errorf("%d are there, want %d (%v)", len(got), 1+maxActivityWaiting, err)
	}
}

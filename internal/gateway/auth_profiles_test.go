package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// authNode is a node that keeps the sessions its sandboxes were given.
type authNode struct {
	policyNode
	amu    sync.Mutex
	auth   map[string]proto.AuthBundle // by "sandbox/agent"
	old    bool                        // it doesn't know agent_auth
	broken bool                        // no session can be read or removed
	gone   []string                    // the sandboxes it was told to delete
}

func (n *authNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes")
	id, agent, isAuth := strings.Cut(strings.Trim(path, "/"), "/auth/")
	n.amu.Lock()
	defer n.amu.Unlock()
	switch {
	case isAuth:
		b, ok := n.auth[id+"/"+agent]
		switch {
		case n.broken:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "no"})
		case !ok:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no"})
		case r.Method == http.MethodDelete:
			n.auth[id+"/"+agent] = proto.AuthBundle{Agent: agent}
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, http.StatusOK, b)
		}
	case r.Method == http.MethodPost && path == "" && !n.old:
		body, _ := io.ReadAll(r.Body)
		var req proto.NodeCreateRequest
		json.Unmarshal(body, &req)
		out := proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"}
		for _, b := range req.Auth {
			n.auth[req.ID+"/"+b.Agent] = b
			out.AgentAuth = append(out.AgentAuth, b.Agent)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		n.policyNode.ServeHTTP(httptest.NewRecorder(), r)
		writeJSON(w, http.StatusOK, out)
	default:
		if r.Method == http.MethodDelete {
			n.gone = append(n.gone, id)
		}
		n.policyNode.ServeHTTP(w, r)
	}
}

// has is the session of agent in a sandbox: its files, without their times.
func (n *authNode) has(id, agent string) string {
	n.amu.Lock()
	defer n.amu.Unlock()
	var out []string
	for _, f := range slices.Sorted(maps.Keys(n.auth[id+"/"+agent].Files)) {
		out = append(out, f+"="+string(n.auth[id+"/"+agent].Files[f].Data))
	}
	return strings.Join(out, " ")
}

// write puts a session in a sandbox, as the agent there would.
func (n *authNode) write(id, agent, data string, at time.Time) {
	a, _ := authbundle.Get(agent)
	n.amu.Lock()
	defer n.amu.Unlock()
	n.auth[id+"/"+agent] = proto.AuthBundle{Agent: agent, Files: map[string]proto.AuthFile{a.Files[0]: {Data: []byte(data), ModTime: at}}}
}

// set changes the node under its lock.
func (n *authNode) set(f func()) {
	n.amu.Lock()
	defer n.amu.Unlock()
	f()
}

type authServer struct {
	*testServer
	node *authNode
	st   store.Store
	log  *bytes.Buffer
}

func newAuthServer(t *testing.T) *authServer {
	st := store.NewMemory()
	log := &bytes.Buffer{}
	s := newTestServer(t, st, func(c *Config) {
		c.Logger, c.PolicyKey = slog.New(slog.NewTextHandler(log, nil)), testClusterSecret
	})
	node := &authNode{auth: map[string]proto.AuthBundle{}}
	node.egress, node.idle = map[string]*proto.EgressPolicy{}, map[string]proto.IdleLimits{}
	s.addNode(node)
	return &authServer{s, node, st, log}
}

// session is one as an agent keeps it.
func session(v string) string { return `{"canary":"` + v + `"}` }

// login goes through a login sandbox and returns its id.
func (s *authServer) login(owner, agent, v string) string {
	s.t.Helper()
	var sb proto.Sandbox
	json.Unmarshal([]byte(s.want(http.StatusCreated, owner, "POST", "/v1/auth-profiles/"+agent+"/login-sandbox", "")), &sb)
	s.node.write(sb.ID, agent, session(v), time.Now().Add(-time.Hour))
	s.want(http.StatusNoContent, owner, "POST", "/v1/auth-profiles/"+agent+"/commit", `{"sandbox_id":"`+sb.ID+`"}`)
	s.want(http.StatusNoContent, owner, "DELETE", "/v1/sandboxes/"+sb.ID, "")
	return sb.ID
}

func with(agents ...string) string {
	b, _ := json.Marshal(map[string]any{"agent_auth": agents})
	return string(b)
}

// stored is the session kept for owner.
func (s *authServer) stored(owner, agent string) string {
	s.t.Helper()
	p, err := s.authProfile(s.t.Context(), owner, agent)
	if err != nil {
		return err.Error()
	}
	for _, f := range p.Bundle.Files {
		return string(f.Data)
	}
	return ""
}

func (s *authServer) profiles(key string) []proto.AuthProfile {
	s.t.Helper()
	var out []proto.AuthProfile
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, key, "GET", "/v1/auth-profiles", "")), &out); err != nil {
		s.t.Fatal(err)
	}
	return out
}

func TestAgentLogin(t *testing.T) {
	s := newAuthServer(t)
	const v = "canary-claude"

	var sb proto.Sandbox
	json.Unmarshal([]byte(s.want(http.StatusCreated, "a", "POST", "/v1/auth-profiles/claude/login-sandbox", "")), &sb)
	if sb.Template != "coding-agent" || sb.ExpiresAt == nil || time.Until(*sb.ExpiresAt) > loginTimeoutSec*time.Second || !slices.Equal(sb.AgentAuth, []string{"claude"}) {
		t.Errorf("login sandbox: %+v", sb)
	}
	if got := s.node.policy(sb.ID); !slices.Equal(got.AllowDomains, authDomains("claude")) || len(got.Credentials) != 0 {
		t.Errorf("the login sandbox reaches %v", got.AllowDomains)
	}
	commit := `{"sandbox_id":"` + sb.ID + `"}`
	if got := s.want(http.StatusConflict, "a", "POST", "/v1/auth-profiles/claude/commit", commit); !strings.Contains(got, "not logged in there yet") {
		t.Errorf("commit before the login: %s", got)
	}
	s.node.write(sb.ID, "claude", session(v), time.Now())
	s.want(http.StatusConflict, "a", "POST", "/v1/auth-profiles/codex/commit", commit)
	s.want(http.StatusNotFound, "b", "POST", "/v1/auth-profiles/claude/commit", commit)
	s.want(http.StatusNoContent, "a", "POST", "/v1/auth-profiles/claude/commit", commit)

	// A sandbox that only uses the login must not be able to become one.
	id := s.make("a", with("claude"))
	if got := s.node.has(id, "claude"); got != ".credentials.json="+session(v) {
		t.Errorf("the sandbox was given %s", got)
	}
	s.want(http.StatusConflict, "a", "POST", "/v1/auth-profiles/claude/commit", `{"sandbox_id":"`+id+`"}`)
	if got := s.node.policy(id).AllowDomains; !slices.Contains(got, "api.anthropic.com") {
		t.Errorf("it reaches %v", got)
	}

	list := s.profiles("a")
	if len(list) != 1 || list[0].Agent != "claude" || list[0].Exclusive || !slices.Equal(list[0].Sandboxes, []string{id}) {
		t.Errorf("listed %+v", list)
	}
	// Nothing shows the session: not the store, not an answer, not the log.
	rec, err := s.st.GetAuthProfile(t.Context(), "a", "claude")
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{
		"store":   rec.Blob,
		"list":    s.want(http.StatusOK, "a", "GET", "/v1/auth-profiles", ""),
		"sandbox": s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+id, ""),
		"log":     s.log.String(),
	} {
		if strings.Contains(text, v) {
			t.Errorf("the %s has the session: %s", where, text)
		}
	}
}

func TestAgentLoginIsTheOwners(t *testing.T) {
	s := newAuthServer(t)
	s.login("a", "claude", "of-a")
	if got := s.want(http.StatusNotFound, "b", "POST", "/v1/sandboxes", with("claude")); !strings.Contains(got, "sp agent login claude") {
		t.Errorf("without a login: %s", got)
	}
	if got := s.profiles("b"); len(got) != 0 {
		t.Errorf("b sees %+v", got)
	}
	s.want(http.StatusNotFound, "b", "DELETE", "/v1/auth-profiles/claude?force=true", "")

	// A row moved to another owner in the database is worth nothing there.
	rec, _ := s.st.GetAuthProfile(t.Context(), "a", "claude")
	rec.OwnerID = "b"
	if err := s.st.PutAuthProfile(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusConflict, "b", "POST", "/v1/sandboxes", with("claude"))

	id := s.make("a", with("claude"))
	s.addKey("k", &proto.KeyPolicy{}, "")
	s.addKey("bound", nil, id)
	s.mint("token", "a", id)
	for _, key := range []string{"k", "bound", "token"} {
		for _, req := range [][3]string{
			{"GET", "/v1/auth-profiles", ""},
			{"PUT", "/v1/auth-profiles/claude", `{"setup_token":"x"}`},
			{"DELETE", "/v1/auth-profiles/claude", ""},
			{"POST", "/v1/auth-profiles/claude/login-sandbox", ""},
			{"POST", "/v1/auth-profiles/claude/commit", `{"sandbox_id":"` + id + `"}`},
			{"POST", "/v1/sandboxes", with("claude")},
		} {
			if rec := s.call(t.Context(), key, req[0], req[1], req[2]); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: %s %s = %d", key, req[0], req[1], rec.Code)
			}
		}
	}
	if got := s.stored("a", "claude"); got != session("of-a") {
		t.Errorf("a's login is now %s", got)
	}
}

func TestAgentAuthRefused(t *testing.T) {
	s := newAuthServer(t)
	s.login("a", "claude", "v")
	s.putConfig("ant", "sk", SecretConfig{Bindings: []Binding{to("api.anthropic.com", "X-Api-Key", "")}})
	s.putConfig("gh", "v", SecretConfig{Env: []string{"GH_TOKEN"}, Bindings: []Binding{to("api.github.com", "Authorization", "bearer")}})
	body := func(secret string) string {
		return `{"agent_auth":["claude"],"egress":{"allow_domains":["api.github.com"],"credentials":[{"secret":"` + secret + `"}]}}`
	}
	for name, tc := range map[string]struct {
		code int
		body string
	}{
		"unknown agent":       {http.StatusBadRequest, with("cursor")},
		"twice":               {http.StatusBadRequest, with("claude", "claude")},
		"with its API key":    {http.StatusBadRequest, body("ant")},
		"not logged in there": {http.StatusNotFound, with("claude", "codex")},
	} {
		if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", tc.body); rec.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.code)
		}
	}
	id := s.make("a", body("gh")) // both tracks at once
	if got := s.node.policy(id); len(got.Credentials) != 1 || !slices.Contains(got.AllowDomains, "api.github.com") || !slices.Contains(got.AllowDomains, "claude.ai") {
		t.Errorf("with a secret too: %v, %d credentials", got.AllowDomains, len(got.Credentials))
	}
	s.want(http.StatusBadRequest, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["api.anthropic.com"],"credentials":[{"secret":"ant"}]}`)
	s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes/"+id+"/fork", "{}")

	// An old node would leave the agent signed out without a word.
	s.node.set(func() { s.node.old = true })
	if got := s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes", with("claude")); !strings.Contains(got, "too old") {
		t.Errorf("an old node: %s", got)
	}
	if got := s.listed("a"); !slices.Equal(got, []string{id}) {
		t.Errorf("left behind: %v, want only %s", got, id)
	}
}

func TestExclusiveLoginIsInOneSandbox(t *testing.T) {
	s := newAuthServer(t)
	s.login("a", "codex", "v1")
	first := s.make("a", with("codex"))
	if got := s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes", with("codex")); !strings.Contains(got, "sp secret set openai") {
		t.Errorf("a second one: %s", got)
	}
	if got := s.listed("a"); !slices.Equal(got, []string{first}) {
		t.Errorf("the refused one was left: %v", got)
	}
	s.want(http.StatusConflict, "a", "DELETE", "/v1/auth-profiles/codex", "")

	// What the first one renewed is what the next one starts with.
	s.node.write(first, "codex", session("v2"), time.Now())
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/"+first, "")
	second := s.make("a", with("codex"))
	if got := s.node.has(second, "codex"); got != "auth.json="+session("v2") {
		t.Errorf("the next one was given %s", got)
	}

	// At once: only one gets it.
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/"+second, "")
	codes := make(chan int, 6)
	for range cap(codes) {
		go func() { codes <- s.call(t.Context(), "a", "POST", "/v1/sandboxes", with("codex")).Code }()
	}
	got := map[int]int{}
	for range cap(codes) {
		got[<-codes]++
	}
	if got[http.StatusCreated] != 1 || got[http.StatusConflict] != cap(codes)-1 {
		t.Errorf("at once: %v", got)
	}
}

func TestRenewedSessionIsKept(t *testing.T) {
	s := newAuthServer(t)
	s.login("a", "claude", "v1")
	one, two := s.make("a", with("claude")), s.make("a", with("claude"))
	record := func(id string) store.Sandbox {
		sb, err := s.st.GetSandbox(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}
	save := func() { s.saveAuths(t.Context(), []store.Sandbox{record(one), record(two)}) }
	want := func(when, v string) {
		t.Helper()
		if got := s.stored("a", "claude"); got != session(v) {
			t.Errorf("%s: stored %s, want %s", when, got, v)
		}
	}

	now := time.Now()
	s.node.write(one, "claude", session("v2"), now.Add(-2*time.Minute))
	save()
	want("renewed", "v2")
	s.node.write(two, "claude", session("older"), now.Add(-3*time.Minute))
	save()
	want("an older one in the other sandbox", "v2")
	s.node.write(two, "claude", `{"cut`, now)
	save()
	want("cut in the middle", "v2")
	s.node.write(two, "claude", session("ahead"), now.Add(24*time.Hour))
	save()
	want("a clock ahead", "ahead")
	time.Sleep(2 * time.Millisecond)
	s.node.write(one, "claude", session("v3"), time.Now())
	s.node.set(func() { s.node.auth[two+"/claude"] = proto.AuthBundle{Agent: "claude"} }) // logged out in it
	save()
	want("renewed after a clock ahead", "v3")

	// The reaper saves too.
	s.node.write(one, "claude", session("v4"), time.Now())
	s.reapExpired(time.Now())
	for end := time.Now().Add(5 * time.Second); s.stored("a", "claude") != session("v4") && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	want("by the reaper", "v4")

	// A new login is not overwritten by a sandbox with the one before.
	s.login("a", "claude", "new")
	s.node.write(one, "claude", session("v5"), time.Now())
	save()
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/"+one, "")
	want("after a new login", "new")
	if strings.Contains(s.log.String(), "canary") {
		t.Errorf("the log has a session: %s", s.log)
	}

	// A session that can't be read doesn't keep a sandbox alive.
	s.node.set(func() { s.node.broken = true })
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/"+two, "")
}

func TestAgentLogout(t *testing.T) {
	s := newAuthServer(t)
	s.want(http.StatusNotFound, "a", "DELETE", "/v1/auth-profiles/codex", "")
	s.login("a", "codex", "v1")
	s.login("a", "claude", "v1")
	both, claude := s.make("a", with("codex", "claude")), s.make("a", with("claude"))
	logout := func(agent string) proto.AuthLogout {
		t.Helper()
		var out proto.AuthLogout
		json.Unmarshal([]byte(s.want(http.StatusOK, "a", "DELETE", "/v1/auth-profiles/"+agent+"?force=true", "")), &out)
		return out
	}
	if got := logout("codex"); fmt.Sprint(got) != fmt.Sprintf("{[%s] []}", both) {
		t.Errorf("logged out in %v", got)
	}
	if s.node.has(both, "codex") != "" || s.node.has(both, "claude") == "" {
		t.Errorf("left in the sandbox: codex %q, claude %q", s.node.has(both, "codex"), s.node.has(both, "claude"))
	}
	s.node.set(func() { s.node.broken = true })
	if got := logout("claude"); len(got.Wiped) != 0 || len(got.Failed) != 2 || !slices.Contains(got.Failed, claude) {
		t.Errorf("with a node that can't: %v", got)
	}
	s.node.set(func() { s.node.broken = false })
	s.node.write(both, "claude", session("late"), time.Now())
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/"+both, "")
	if got := s.profiles("a"); len(got) != 0 {
		t.Errorf("a sandbox brought the login back: %+v", got)
	}
}

func TestSetupToken(t *testing.T) {
	s := newAuthServer(t)
	for body, code := range map[string]int{
		`{"setup_token":""}`:                  http.StatusBadRequest,
		`{"setup_token":"a b"}`:               http.StatusBadRequest,
		`{"setup_token":"a\nb"}`:              http.StatusBadRequest,
		`{"setup_token":"sk-ant-api03-nope"}`: http.StatusBadRequest,
	} {
		if rec := s.call(t.Context(), "a", "PUT", "/v1/auth-profiles/claude", body); rec.Code != code {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	s.want(http.StatusBadRequest, "a", "PUT", "/v1/auth-profiles/codex", `{"setup_token":"x"}`)
	s.want(http.StatusNotFound, "a", "PUT", "/v1/auth-profiles/cursor", `{"setup_token":"x"}`)
	s.want(http.StatusNoContent, "a", "PUT", "/v1/auth-profiles/claude", `{"setup_token":"setup-canary"}`)
	if got := s.node.has(s.make("a", with("claude")), "claude"); got != authbundle.SetupTokenFile+"=setup-canary" {
		t.Errorf("the sandbox was given %s", got)
	}
}

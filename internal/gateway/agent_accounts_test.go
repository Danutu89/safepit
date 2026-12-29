package gateway

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

const accountPath = "/admin/v1/owners/a/agent-accounts/"

func accountServer(t *testing.T, old bool) (*testServer, *ownerNode) {
	return ownerServer(t, store.NewMemory(), old, func(c *Config) { c.PolicyKey = testClusterSecret })
}

func (s *testServer) account(name, body string) proto.AgentAccount {
	s.t.Helper()
	return admIn[proto.AgentAccount](s, 201, "PUT", accountPath+name, body)
}

func readJSON(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
}

// accounts are those that a sandbox says it uses.
func accounts(sb proto.Sandbox) (out []string) {
	for _, a := range sb.AgentAccounts {
		out = append(out, a.Agent+"="+a.Account)
	}
	return out
}

func TestAdminAgentAccounts(t *testing.T) {
	s, _ := accountServer(t, false)
	a := s.account("claude/work", `{"token":"tok-secret-1","expires_at":"2027-01-20T11:00:00+02:00"}`)
	if a.OwnerID != "a" || a.Agent != "claude" || a.Name != "work" || !a.Default || a.Version != 1 || a.ExpiresAt == nil || a.ExpiresAt.Format("15:04 MST") != "09:00 UTC" || a.Rollout == nil {
		t.Errorf("%+v", a)
	}
	if b := s.account("claude/home", `{"token":"tok-secret-2"}`); b.Default {
		t.Error("the second is the default, too")
	}
	s.account("codex/work", `{"token":"tok-secret-3","account_id":"acc-1","email":"a@example.com","plan":"plus"}`)

	// A renewal says only what is new.
	a = admIn[proto.AgentAccount](s, 200, "PATCH", accountPath+"codex/work", `{"token":"tok-secret-4","if_version":1}`)
	if a.Version != 2 || a.AccountID != "acc-1" || a.Plan != "plus" || a.Email != "a@example.com" {
		t.Errorf("%+v", a)
	}
	s.admCode(409, proto.CodeVersionConflict, "PATCH", accountPath+"codex/work", `{"token":"x","if_version":1}`)
	s.admCode(409, proto.CodeVersionConflict, "PUT", accountPath+"codex/work", `{"token":"x","account_id":"a","if_version":0}`)
	a = admIn[proto.AgentAccount](s, 200, "PATCH", accountPath+"claude/home", `{"default":true}`)
	if !a.Default || admIn[proto.AgentAccount](s, 200, "GET", accountPath+"claude/work", "").Default {
		t.Error("the default did not move")
	}

	rec := s.adm("GET", "/admin/v1/owners/a/agent-accounts", "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "tok-secret") || strings.Count(rec.Body.String(), `"agent"`) != 3 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "nope/x", `{"token":"t-1"}`},
		{"PUT", "claude/a%20b", `{"token":"t-1"}`},
		{"PUT", "claude/x", `{"token":"sk-ant-api03-tok-secret"}`},
		{"PUT", "codex/x", `{"token":"tok-secret"}`},
		{"PUT", "claude/x", `{"token":"t-1","expires_at":"tomorrow"}`},
		{"PATCH", "claude/work", `{}`},
		{"PATCH", "claude/work", `{"default":false}`},
	} {
		if rec := s.adm(tc.method, accountPath+tc.path, tc.body); rec.Code != 400 || strings.Contains(rec.Body.String(), "tok-secret") {
			t.Errorf("%s %s %s: %d %s", tc.method, tc.path, tc.body, rec.Code, rec.Body)
		}
	}
	for _, m := range []string{"GET", "DELETE"} {
		s.admCode(404, "not_found", m, accountPath+"claude/nope", "")
	}
	// An account is no secret, and the other way around.
	s.admCode(404, "not_found", "DELETE", "/admin/v1/owners/a/secrets/claude%2Fwork?force=true", "")
	if l := admIn[[]proto.AdminSecret](s, 200, "GET", "/admin/v1/owners/a/secrets", ""); len(l) != 0 {
		t.Errorf("%+v", l)
	}

	var of []proto.AgentAccountInfo
	readJSON(t, s.want(200, "a", "GET", "/v1/agent-accounts", ""), &of)
	if len(of) != 3 || of[0].Agent != "claude" || of[0].Name != "home" || !of[0].Default || of[1].ExpiresAt == nil {
		t.Errorf("%+v", of)
	}
	readJSON(t, s.want(200, "b", "GET", "/v1/agent-accounts", ""), &of)
	if len(of) != 0 {
		t.Errorf("another owner sees %+v", of)
	}
}

func TestSandboxWithAccounts(t *testing.T) {
	s, node := accountServer(t, false)
	s.account("claude/work", `{"token":"c-work"}`)
	s.account("claude/home", `{"token":"c-home"}`)
	s.account("codex/only", `{"token":"x-only","account_id":"acc"}`)
	admIn[proto.AgentAccount](s, 201, "PUT", "/admin/v1/owners/b/agent-accounts/agy/theirs", `{"token":"g-1"}`)

	id := s.make("a", `{"agent_auth":["claude","codex=only"],"egress":{"allow_domains":["x.org"]}}`)
	if got := accounts(s.sandbox("a", id)); !slices.Equal(got, []string{"claude=work", "codex=only"}) {
		t.Errorf("it uses %q", got)
	}
	const both = "api.anthropic.com Authorization Bearer c-work, chatgpt.com Authorization Bearer x-only, chatgpt.com ChatGPT-Account-ID acc"
	if got := node.creds(id); got != both {
		t.Errorf("the node got %q", got)
	}
	p := node.policy(id)
	if !p.Credentials[0].Allow || p.Credentials[0].Env["CLAUDE_CODE_OAUTH_TOKEN"] != authbundle.Placeholder || len(p.Credentials[1].Files) != 1 || !slices.Equal(p.AllowDomains, []string{"x.org"}) {
		t.Errorf("%+v", p)
	}
	for _, c := range p.Credentials {
		for _, f := range c.Files {
			if strings.Contains(f.Data, "x-only") {
				t.Error("the token is in the file")
			}
		}
	}

	// The egress of the client is apart from the accounts.
	s.want(204, "a", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["y.org"]}`)
	s.want(200, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"credentials":[{"domain":"y.org","header":"H","value":"v"}]}`)
	if got := node.creds(id); got != "y.org H v, "+both {
		t.Errorf("after changes of the egress: %q", got)
	}
	for _, d := range []string{"api.anthropic.com", "*.anthropic.com", "*"} {
		s.want(400, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"credentials":[{"domain":"`+d+`","header":"X-Other","value":"v"}]}`)
		s.want(400, "a", "POST", "/v1/sandboxes", `{"agent_auth":["claude"],"egress":{"credentials":[{"domain":"`+d+`","header":"X-Other","value":"v"}]}}`)
	}

	// Another account, live, and a renewed token.
	set := func(code int, key, list string) proto.Sandbox {
		t.Helper()
		var sb proto.Sandbox
		readJSON(t, s.want(code, key, "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":`+list+`}`), &sb)
		return sb
	}
	if got := accounts(set(200, "a", `["claude=home"]`)); !slices.Equal(got, []string{"claude=home"}) || node.creds(id) != "y.org H v, api.anthropic.com Authorization Bearer c-home" {
		t.Errorf("%q, the node has %q", got, node.creds(id))
	}
	if ro := admIn[proto.AgentAccount](s, 200, "PATCH", accountPath+"claude/home", `{"token":"c-home-2"}`).Rollout; ro.Sandboxes != 1 {
		t.Errorf("%+v", ro)
	}
	until(t, "the renewed token is there", func() bool { return strings.HasSuffix(node.creds(id), "Bearer c-home-2") })

	// A copy has what its source has.
	if fork := s.fork("a", id); !slices.Equal(accounts(fork), []string{"claude=home"}) || !strings.HasSuffix(node.creds(fork.ID), "Bearer c-home-2") {
		t.Errorf("the copy uses %q: %q", accounts(fork), node.creds(fork.ID))
	}

	s.admCode(409, proto.CodeAccountInUse, "DELETE", accountPath+"claude/home", "")
	if sb := set(200, "a", `[]`); sb.AgentAccounts != nil || node.creds(id) != "y.org H v" {
		t.Errorf("%+v, the node has %q", sb.AgentAccounts, node.creds(id))
	}
	for _, tc := range []struct {
		code int
		body string
	}{
		{404, `["claude=nope"]`}, {404, `["agy=theirs"]`}, {404, `["copilot"]`}, {400, `["nope"]`}, {400, `["claude","claude=home"]`}, {400, `null`},
		{409, `["agy"]`}, // only an old login could be meant
	} {
		s.want(tc.code, "a", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":`+tc.body+`}`)
	}
	s.want(404, "b", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":[]}`)

	// Without a default, the agent alone says too little.
	admIn[struct{}](s, 204, "DELETE", accountPath+"claude/work?force=true", "")
	s.account("claude/third", `{"token":"c-3"}`)
	s.refused(409, proto.CodeAccountAmbiguous, "a", "POST", "/v1/sandboxes", `{"agent_auth":["claude"]}`)
}

func TestDeletedAccountInSandboxes(t *testing.T) {
	s, node := accountServer(t, false)
	s.account("codex/x", `{"token":"x-1","account_id":"acc"}`)
	id := s.make("a", `{"agent_auth":["codex"]}`)
	admIn[struct{}](s, 204, "DELETE", accountPath+"codex/x?force=true", "")
	until(t, "the token is gone", func() bool { return !strings.Contains(node.creds(id), "x-1") })
	for _, c := range node.policy(id).Credentials {
		if !c.Gone || !c.Allow || c.Files != nil {
			t.Errorf("%+v", c)
		}
	}
}

func TestRestrictedKeysAndAccounts(t *testing.T) {
	s, node := accountServer(t, false)
	s.account("claude/work", `{"token":"c-work"}`)
	s.account("claude/home", `{"token":"c-home"}`)
	s.account("codex/x", `{"token":"x-1","account_id":"acc"}`)
	mk := admIn[proto.NewKey](s, 201, "POST", "/admin/v1/owners/a/keys", `{"name":"k","policy":{"egress":{"allow_domains":["x.org"]},"agent_accounts":["claude=work","codex=x"]}}`)
	s.keys["k"] = mk.Key
	s.addKey("none", &proto.KeyPolicy{Egress: allow("x.org")}, "")
	for _, bad := range []string{"claude=nope", "claude", "nope=x"} {
		if rec := s.adm("POST", "/admin/v1/owners/a/keys", `{"policy":{"agent_accounts":["`+bad+`"]}}`); rec.Code != 400 {
			t.Errorf("%s: %d %s", bad, rec.Code, rec.Body)
		}
	}

	if got := node.creds(s.make("k", `{}`)); got != "" {
		t.Errorf("without agent_auth: %q", got)
	}
	id := s.make("k", `{"agent_auth":["claude"]}`)
	if got := node.creds(id); got != "api.anthropic.com Authorization Bearer c-work" {
		t.Errorf("%q", got)
	}
	s.want(403, "k", "POST", "/v1/sandboxes", `{"agent_auth":["claude=home"]}`)
	s.want(403, "none", "POST", "/v1/sandboxes", `{"agent_auth":["claude"]}`)
	s.want(403, "k", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":["claude=home"]}`)
	s.want(200, "k", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":["claude","codex"]}`)
	s.want(200, "k", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":[]}`)
	if got := node.creds(id); !strings.Contains(got, "c-work") || !strings.Contains(got, "x-1") {
		t.Errorf("%q", got)
	}
	s.fork("k", id)
	var of []proto.AgentAccountInfo
	readJSON(t, s.want(200, "k", "GET", "/v1/agent-accounts", ""), &of)
	if len(of) != 2 || of[0].Name != "work" {
		t.Errorf("it sees %+v", of)
	}
	s.admCode(409, proto.CodeAccountInUse, "DELETE", accountPath+"claude/work", "")

	// Its copy can't have more than the key has.
	s.want(200, "a", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":["claude=home"]}`)
	s.want(403, "k", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
}

func TestAccountsNeedANewNode(t *testing.T) {
	s, _ := accountServer(t, true)
	s.account("claude/work", `{"token":"c-work"}`)
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{"agent_auth":["claude"]}`)
	id := s.make("a", `{}`)
	s.refused(409, proto.CodeNodeTooOld, "a", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":["claude"]}`)
	s.want(200, "a", "PUT", "/v1/sandboxes/"+id+"/agent-auth", `{"agent_auth":[]}`)
}

// Whoever writes in the database can't give an account to another owner, or
// make it one of another vendor.
func TestSealedAccounts(t *testing.T) {
	sec, err := sealAccount("key", "a", "claude", "work", accountConfig{Email: "x"}, "tok-secret")
	if err != nil || strings.Contains(sec.Value+sec.Config, "tok-secret") {
		t.Fatalf("%v %+v", err, sec)
	}
	if _, token, err := openAccount("key", sec); err != nil || token != "tok-secret" {
		t.Fatalf("%q %v", token, err)
	}
	for what, change := range map[string]func(*store.Secret){
		"owner": func(s *store.Secret) { s.OwnerID = "b" }, "agent": func(s *store.Secret) { s.Name = "opencode-go/work" },
		"config": func(s *store.Secret) { s.Config = "{}" },
	} {
		other := sec
		change(&other)
		if _, _, err := openAccount("key", other); err == nil {
			t.Errorf("opened with another %s", what)
		}
	}
	if _, _, err := openSecret("key", sec); err == nil {
		t.Error("read as a named secret")
	}
}

func TestAccountsStayWithOldLogins(t *testing.T) {
	s, _ := accountServer(t, false)
	if got := authbundle.AllAgents(); !reflect.DeepEqual(got, []string{"agy", "claude", "codex", "copilot", "opencode", "opencode-go"}) {
		t.Errorf("%q", got)
	}
	// No account: it is the login of before, and there is none.
	if body := s.want(404, "a", "POST", "/v1/sandboxes", `{"agent_auth":["claude"]}`); !strings.Contains(body, "sp agent login claude") {
		t.Error(body)
	}
	s.want(http.StatusNoContent, "a", "PUT", "/v1/auth-profiles/claude", `{"setup_token":"old-1"}`)
	s.account("copilot/x", `{"token":"gh"}`)
	// Both would be used at one place.
	if body := s.want(400, "a", "POST", "/v1/sandboxes", `{"agent_auth":["claude"],"egress":{"credentials":[{"domain":"api.anthropic.com","header":"H","value":"v"}]}}`); !strings.Contains(body, "agent_auth claude") {
		t.Error(body)
	}
}

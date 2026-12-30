package gateway

import (
	"fmt"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The policy of a sandbox says which named secret a credential is from, to those
// who may use that secret, and that one was deleted.
func TestEgressNamesItsSecrets(t *testing.T) {
	s, _ := rolloutServer(t, store.NewMemory())
	// Two secrets for the same place: the domain alone doesn't tell them apart.
	for name, header := range map[string]string{"gh": "X-One", "gh-two": "X-Two"} {
		admIn[proto.AdminSecret](s, 201, "PUT", secretPath+name, fmt.Sprintf(`{"bindings":[{"domain":"x.org","header":%q}],"value":"v-1"}`, header))
	}
	s.addKey("k", &proto.KeyPolicy{Secrets: []string{"gh"}, Egress: allow("x.org")}, "")
	mine := s.make("k", `{}`)
	both := func(more string) string {
		return `{"credentials":[{"secret":"gh"},{"secret":"gh-two","allow_http":true}` + more + `]}`
	}
	byValue := `,{"domain":"v.org","header":"X-Key","value":"v"}`

	forA := proto.HeaderOwner + ": a"
	get := func(as, id string) []proto.CredentialInfo {
		t.Helper()
		path := "/v1/sandboxes/" + id + "/egress"
		if as == "admin" {
			return admIn[proto.EgressInfo](s, 200, "GET", path, "", forA).Credentials
		}
		return decode[proto.EgressInfo](t, s.want(200, as, "GET", path, "")).Credentials
	}
	is := func(what string, got []proto.CredentialInfo, want ...proto.CredentialInfo) {
		t.Helper()
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s: %+v, want %+v", what, got, want)
		}
	}
	one := proto.CredentialInfo{Domain: "x.org", Header: "X-One", Secret: "gh"}
	two := proto.CredentialInfo{Domain: "x.org", Header: "X-Two", Secret: "gh-two", AllowHTTP: true}
	value := proto.CredentialInfo{Domain: "v.org", Header: "X-Key"}

	patch := "/v1/sandboxes/" + mine + "/egress"
	is("the answer of PATCH", decode[proto.EgressInfo](t, s.want(200, "a", "PATCH", patch, both(byValue))).Credentials, one, two, value)
	is("a key without a policy", get("a", mine), one, two, value)
	is("the admin token for the owner", get("admin", mine), one, two, value)
	unnamed := two
	unnamed.Secret = ""
	is("a key that may use only one", get("k", mine), one, unnamed, value)
	is("the answer of its PATCH", decode[proto.EgressInfo](t, s.want(200, "k", "PATCH", patch, `{"credentials":[{"secret":"gh"}]}`)).Credentials, one)
	s.want(404, "b", "GET", patch, "")

	// What an answer has is no request.
	s.want(400, "a", "PATCH", patch, `{"credentials":[{"domain":"x.org","secret":"gh"}]}`)
	s.want(400, "a", "PATCH", patch, `{"credentials":[{"secret":"gh","gone":true}]}`)

	s.want(200, "a", "PATCH", patch, both(""))
	admIn[struct{}](s, 204, "DELETE", secretPath+"gh-two?force=true", "")
	two.Gone, unnamed.Gone = true, true
	until(t, "gh-two is gone", func() bool { c := get("a", mine); return len(c) == 2 && c[1].Gone })
	is("after the deletion", get("a", mine), one, two)
	is("after the deletion, for the key", get("k", mine), one, unnamed)
}

// An account isn't one of the secrets: the sandbox has it in agent_accounts.
func TestEgressDoesNotNameAccounts(t *testing.T) {
	s, _ := accountServer(t, false)
	s.account("claude/work", `{"token":"t-1"}`)
	id := s.make("a", `{"agent_auth":["claude=work"]}`)
	creds := decode[proto.EgressInfo](t, s.want(200, "a", "GET", "/v1/sandboxes/"+id+"/egress", "")).Credentials
	if len(creds) == 0 {
		t.Error("no credential of the account")
	}
	for _, c := range creds {
		if c.Secret != "" {
			t.Errorf("an account as the secret %q", c.Secret)
		}
	}
}

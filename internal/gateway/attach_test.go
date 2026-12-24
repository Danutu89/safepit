package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// env is what a sandbox is told to have instead of the values of its secrets.
func (n *policyNode) env(id string) string {
	out := map[string]string{}
	for _, c := range n.policy(id).Credentials {
		maps.Copy(out, c.Env)
	}
	return strings.TrimPrefix(fmt.Sprint(out), "map")
}

// naming is a body that attaches secrets, with more in front of it.
func naming(more string, secrets ...string) string {
	creds := []map[string]string{}
	for _, name := range secrets {
		creds = append(creds, map[string]string{"secret": name})
	}
	b, _ := json.Marshal(creds)
	return `{` + more + `"egress":{"allow_domains":["x.org","y.org"],"credentials":` + string(b) + `}}`
}

// The placeholder goes to the node with the policy, so whatever keeps or
// copies the policy has it too.
func TestPlaceholderGoesWithTheSecret(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	const value = "canary-value"
	s.putConfig("gh", value, SecretConfig{Env: []string{"GH_TOKEN", "GITHUB_TOKEN"}, Bindings: []Binding{to("x.org", "Authorization", "bearer"), to("y.org", "X-Key", "")}})
	s.putConfig("own", value+"2", SecretConfig{Env: []string{"OWN"}, Placeholder: "sk-ant-fake", Bindings: []Binding{to("*.z.org", "X-Key", "")}})
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org", "y.org"), Secrets: []string{"gh"}}, "")
	const want = "[GH_TOKEN:sp-proxy-managed GITHUB_TOKEN:sp-proxy-managed]"

	ids := map[string]string{
		"by name":    s.make("a", naming(`"env":{"PORT":"8080"},`, "gh")),
		"of the key": s.make("k", `{}`),
		"MCP":        s.sandboxOf("k", "create_sandbox", `{}`).SandboxID,
	}
	for how, id := range ids {
		if got := node.env(id); got != want {
			t.Errorf("%s: the sandbox gets %s", how, got)
		}
		if got := node.env(s.fork("a", id).ID); got != want {
			t.Errorf("%s: its fork gets %s", how, got)
		}
		if got := s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+id+"/egress", ""); strings.Contains(got, value) {
			t.Errorf("%s: the answer has the value", how)
		}
	}
	url := "/v1/sandboxes/" + ids["by name"] + "/egress"
	s.want(http.StatusOK, "a", "PATCH", url, `{"credentials":[{"secret":"own"}]}`)
	if got := node.env(ids["by name"]); got != "[OWN:sk-ant-fake]" {
		t.Errorf("attached live, the sandbox gets %s", got)
	}
}

func TestVariableOfASecret(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	s.putConfig("gh", "v1", SecretConfig{Env: []string{"GH_TOKEN"}, Bindings: []Binding{to("x.org", "Authorization", "bearer")}})
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org"), Secrets: []string{"gh"}}, "")
	for key, body := range map[string]string{
		"a": naming(`"env":{"GH_TOKEN":"real-one"},`, "gh"),
		"k": `{"env":{"GH_TOKEN":"real-one"}}`, // it has the secret without naming it
	} {
		got := s.want(http.StatusBadRequest, key, "POST", "/v1/sandboxes", body)
		if !strings.Contains(got, "GH_TOKEN") || strings.Contains(got, "real-one") {
			t.Errorf("%s: %s", key, got)
		}
	}
	// Only the server says what a sandbox gets for a credential.
	for _, cred := range []string{
		`{"domain":"x.org","header":"X","value":"v","env":{"LD_PRELOAD":"/x"}}`,
		`{"secret":"gh","env":{"LD_PRELOAD":"/x"}}`,
	} {
		s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", `{"egress":{"allow_domains":["x.org"],"credentials":[`+cred+`]}}`)
	}
	if node.created != 0 {
		t.Error("a refused sandbox was started")
	}
	s.make("a", `{"env":{"GH_TOKEN":"mine"}}`) // without the secret it is a variable like any other
}

// Of two credentials for one header of one host only one could be sent.
func TestSecretsThatClash(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	one := func(domain, header, env, placeholder string) SecretConfig {
		return SecretConfig{Env: []string{env}, Placeholder: placeholder, Bindings: []Binding{to(domain, header, "")}}
	}
	s.putConfig("work", "v1", one("api.x.org", "X-Key", "KEY", ""))
	s.putConfig("home", "v2", one("*.x.org", "x-key", "HOME_KEY", ""))
	s.putConfig("other", "v3", one("y.org", "X-Key", "KEY", "other-placeholder"))
	s.putConfig("same", "v4", one("z.org", "X-Key", "KEY", ""))
	raw := func(domain string) string {
		return `{"egress":{"allow_domains":["x.org"],"credentials":[{"secret":"work"},{"domain":"` + domain + `","header":"x-KEY","value":"v"}]}}`
	}
	for what, body := range map[string]string{
		"same header and host":            naming("", "work", "home"),
		"twice the same":                  naming("", "work", "work"),
		"variable with two placeholders":  naming("", "work", "other"),
		"value of the request, same host": raw("api.x.org"),
	} {
		t.Log(what)
		s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", body)
	}
	s.addKey("k", &proto.KeyPolicy{Egress: allow("*.x.org"), Secrets: []string{"work", "home"}}, "")
	s.want(http.StatusBadRequest, "k", "POST", "/v1/sandboxes", `{}`)
	if node.created != 0 {
		t.Error("a refused sandbox was started")
	}
	s.make("k", `{"egress":{"allow_domains":["*.x.org"],"credentials":[{"secret":"home"}]}}`)
	s.make("a", naming("", "work", "same"))
	s.make("a", raw("other.org"))
}

func TestListSecrets(t *testing.T) {
	s, _ := secretServer(t, store.NewMemory())
	list := func(key string) string {
		t.Helper()
		return strings.TrimSpace(s.want(http.StatusOK, key, "GET", "/v1/secrets", ""))
	}
	if got := list("a"); got != `[]` {
		t.Errorf("none: %s", got)
	}
	s.putConfig("anthropic", "canary-value", SecretConfig{Env: []string{"ANTHROPIC_API_KEY"}, Bindings: []Binding{to("api.anthropic.com", "x-api-key", "")}})
	s.putSecret("gh", "x.org", "canary-value")
	const (
		anthropic = `{"name":"anthropic","bindings":[{"domain":"api.anthropic.com","header":"x-api-key"}],"env":["ANTHROPIC_API_KEY"]}`
		gh        = `{"name":"gh","bindings":[{"domain":"x.org","header":"Authorization"}],"env":[]}`
	)
	if got := list("a"); got != `[`+anthropic+`,`+gh+`]` {
		t.Errorf("got %s", got)
	}
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org"), Secrets: []string{"gh"}}, "")
	s.addKey("none", &proto.KeyPolicy{Egress: allow("x.org")}, "")
	if got := list("k"); got != `[`+gh+`]` {
		t.Errorf("a key sees %s", got)
	}
	if got := list("none"); got != `[]` {
		t.Errorf("a key without secrets sees %s", got)
	}
	// One moved to another destination in the database isn't believed.
	all, _ := s.cfg.Store.ListSecrets(t.Context(), "a")
	all[0].Config = strings.Replace(all[0].Config, "api.anthropic.com", "evil.com", 1)
	if err := s.cfg.Store.PutSecret(t.Context(), all[0]); err != nil {
		t.Fatal(err)
	}
	if got := list("a"); got != `[`+gh+`]` {
		t.Errorf("changed in the database: %s", got)
	}
}

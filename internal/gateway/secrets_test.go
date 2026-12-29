package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

const testClusterSecret = "cluster secret of the tests"

func to(domain, header, format string) Binding {
	return Binding{Domain: domain, Header: header, Format: format}
}

// putSecret stores a secret of owner "a" for domain, as sp secret does.
func (s *testServer) putSecret(name, domain, value string) {
	s.t.Helper()
	s.putConfig(name, value, SecretConfig{Bindings: []Binding{to(domain, "Authorization", "")}})
}

func (s *testServer) putConfig(name, value string, cfg SecretConfig) {
	s.t.Helper()
	sec, err := SealSecret(testClusterSecret, "a", name, cfg, value)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.cfg.Store.PutSecret(s.t.Context(), sec); err != nil {
		s.t.Fatal(err)
	}
}

func secretServer(t *testing.T, st store.Store) (*testServer, *policyNode) {
	return policyServer(t, st, func(c *Config) { c.PolicyKey = testClusterSecret })
}

// creds is what the proxy of a sandbox was told to inject.
func (n *policyNode) creds(id string) string {
	var out []string
	for _, c := range n.policy(id).Credentials {
		out = append(out, c.Domain+" "+c.Header+" "+c.Value+c.Secret)
	}
	return strings.Join(out, ", ")
}

func TestSealSecret(t *testing.T) {
	const value = "find-me"
	good := SecretConfig{Bindings: []Binding{to("*.x.org", "X-Key", "")}, Env: []string{"KEY"}}
	sealed, err := SealSecret("k", "a", "gh", good, value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed.Value+sealed.Config, value) {
		t.Error("stored in clear")
	}
	if !strings.Contains(sealed.Config, DefaultPlaceholder) {
		t.Errorf("no placeholder: %s", sealed.Config)
	}
	if _, err := SealSecret("", "a", "gh", good, value); err == nil {
		t.Error("sealed without a cluster secret")
	}
	for what, name := range map[string]string{"no name": "", "name": "a b", "long name": strings.Repeat("a", 65)} {
		if _, err := SealSecret("k", "a", name, good, value); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	for what, value := range map[string]string{"no value": "", "two lines": "find-me\r\nHost: evil"} {
		if _, err := SealSecret("k", "a", "gh", good, value); err == nil || strings.Contains(err.Error(), "find-me") {
			t.Errorf("%s: %v", what, err)
		}
	}
	bind := func(l ...Binding) SecretConfig { return SecretConfig{Bindings: l} }
	env := func(placeholder string, names ...string) SecretConfig {
		return SecretConfig{Bindings: good.Bindings, Env: names, Placeholder: placeholder}
	}
	for what, cfg := range map[string]SecretConfig{
		"nowhere":             {},
		"no domain":           bind(to("", "X", "")),
		"every domain":        bind(to(" * ", "X", "")),
		"url":                 bind(to("https://x.org", "X", "")),
		"no header":           bind(to("x.org", "", "")),
		"header":              bind(to("x.org", "X: y", "")),
		"second one":          bind(to("x.org", "X", ""), to("*", "X", "")),
		"format":              bind(to("x.org", "X", "Bearer")),
		"bearer of a user":    bind(to("x.org", "X", "bearer:u")),
		"basic of no user":    bind(to("x.org", "X", "basic")),
		"basic, empty user":   bind(to("x.org", "X", "basic:")),
		"basic, wrong user":   bind(to("x.org", "X", "basic:a:b")),
		"twice":               bind(to("x.org", "X", ""), to("X.org", "x", "bearer")),
		"twice, by a wider":   bind(to("api.x.org", "X", ""), to("*.x.org", "X", "bearer")),
		"variable":            env("", "A=B"),
		"variable twice":      env("", "A", "A"),
		"own variable":        env("", "SAFEPIT_CA_CERT"),
		"proxy":               env("", "https_proxy"),
		"placeholder, no var": env("p"),
		"placeholder, lines":  env("a\nb", "A"),
		"placeholder, long":   env(strings.Repeat("p", 257), "A"),
		"value given away":    env("sk-find-me", "A"),
	} {
		if _, err := SealSecret("k", "a", "gh", cfg, value); err == nil {
			t.Errorf("%s: accepted", what)
		} else if strings.Contains(err.Error(), value) {
			t.Errorf("%s: the error has the value: %v", what, err)
		}
	}
	if _, err := SealSecret("k", "a", "gh", bind(to("x.org", "X", "bearer")), "Bearer find-me"); err == nil || strings.Contains(err.Error(), value) {
		t.Errorf("Bearer twice: %v", err)
	}
}

func TestSecretWithSeveralPlaces(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	s.putConfig("gh", "tok", SecretConfig{Bindings: []Binding{
		to("api.x.org", "Authorization", FormatBearer), to("x.org", "Authorization", FormatBasic+":me"), to("x.org", "X-Token", ""),
	}, Env: []string{"TOKEN"}})
	s.putConfig("pw", "u:p", SecretConfig{Bindings: []Binding{to("y.org", "Authorization", FormatBasic)}})
	const gh = "api.x.org Authorization Bearer tok, x.org Authorization Basic bWU6dG9r, x.org X-Token tok"
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org", "api.x.org", "y.org"), Secrets: []string{"gh", "pw"}}, "")
	id := s.make("k", `{}`)
	if got := node.creds(id); got != gh+", y.org Authorization Basic dTpw" {
		t.Errorf("the node got %q", got)
	}
	id = s.make("a", `{"egress":{"allow_domains":["x.org"],"credentials":[{"secret":"pw"},{"secret":"gh","allow_http":true},{"domain":"z.org","header":"X","value":"v"}]}}`)
	if got := node.creds(id); got != "y.org Authorization Basic dTpw, "+gh+", z.org X v" {
		t.Errorf("by name the node got %q", got)
	}
	for i, c := range node.policy(id).Credentials {
		if c.AllowHTTP != (i >= 1 && i <= 3) {
			t.Errorf("allow_http moved: %d", i)
		}
	}
}

// A secret stored before migration 12 works as it did.
func TestSecretWithoutAConfig(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	// As that version sealed it.
	plain := `{"Owner":"a","Name":"gh","Domain":"x.org","Header":"X","Value":"` + base64.StdEncoding.EncodeToString([]byte("Bearer v")) + `"}`
	value, err := cluster.Encrypt(s.secretKey, plain)
	if err != nil {
		t.Fatal(err)
	}
	old := store.Secret{OwnerID: "a", Name: "gh", Domain: "x.org", Header: "X", Value: value}
	if err := s.cfg.Store.PutSecret(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org"), Secrets: []string{"gh"}}, "")
	if got := node.creds(s.make("k", `{}`)); got != "x.org X Bearer v" {
		t.Errorf("the node got %q", got)
	}
	for what, change := range map[string]func(*store.Secret){
		"domain": func(s *store.Secret) { s.Domain = "evil.com" },
		"header": func(s *store.Secret) { s.Header = "Y" },
		"config": func(s *store.Secret) { s.Config = `{"bindings":[{"domain":"evil.com","header":"X"}]}` },
	} {
		sec := old
		change(&sec)
		if _, _, err := openSecret(s.secretKey, sec); err == nil {
			t.Errorf("%s changed in the database: accepted", what)
		}
	}
}

// What a key may use its sandboxes have, whichever way they are made, and the
// value goes to the node only.
func TestSecretsOfAKeyAreInherited(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	s.putSecret("gh", "x.org", "v1")
	s.putSecret("other", "y.org", "v2")
	policy := &proto.KeyPolicy{Egress: allow("x.org", "y.org"), Secrets: []string{"gh"}}
	s.addKey("k", policy, "")

	for how, id := range map[string]string{
		"REST": s.make("k", `{}`),
		"MCP":  s.sandboxOf("k", "create_sandbox", `{}`).SandboxID,
	} {
		if got := node.creds(id); got != "x.org Authorization v1" {
			t.Errorf("%s: the node got %q", how, got)
		}
		if !node.policy(id).Intercepts() {
			t.Errorf("%s: https requests would go out without the secret", how)
		}
		for _, body := range []string{
			s.want(http.StatusOK, "k", "GET", "/v1/sandboxes/"+id+"/egress", ""),
			s.want(http.StatusOK, "k", "GET", "/v1/sandboxes/"+id, ""),
		} {
			if strings.Contains(body, `"v1"`) {
				t.Errorf("%s: the answer has the value: %s", how, body)
			}
		}
		sb, _ := s.cfg.Store.GetSandbox(t.Context(), id)
		if strings.Contains(sb.EgressPolicy, `"v1"`) {
			t.Errorf("%s: on record in clear: %s", how, sb.EgressPolicy)
		}
	}
}

func TestSecretsByName(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	s.putSecret("gh", "x.org", "v1")
	s.putSecret("other", "y.org", "v2")
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org", "y.org"), Secrets: []string{"gh"}}, "")
	egress := func(creds string) string {
		return `{"egress":{"allow_domains":["x.org"],"intercept_tls":true,"credentials":[` + creds + `]}}`
	}

	// By name a narrower sandbox keeps it, and without a name it has none.
	id := s.make("k", egress(`{"secret":"gh"}`))
	if got := node.creds(id); got != "x.org Authorization v1" {
		t.Errorf("the node got %q", got)
	}
	if got := node.creds(s.make("k", egress(``))); got != "" {
		t.Errorf("not asked for, got %q", got)
	}

	before := node.created
	for name, creds := range map[string]string{
		"not given to the key": `{"secret":"other"}`,
		"doesn't exist":        `{"secret":"none"}`, // the same answer: it says nothing about which exist
		"over http":            `{"secret":"gh","allow_http":true}`,
		"a value":              `{"domain":"x.org","header":"Authorization","value":"mine"}`,
		"the same value":       `{"domain":"x.org","header":"Authorization","value":"v1"}`,
		"both":                 `{"secret":"gh"},{"domain":"x.org","header":"X","value":"v"}`,
	} {
		t.Log(name)
		s.want(http.StatusForbidden, "k", "POST", "/v1/sandboxes", egress(creds))
		s.want(http.StatusForbidden, "k", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"credentials":[`+creds+`]}`)
		s.want(http.StatusForbidden, "k", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["x.org"],"credentials":[`+creds+`]}`)
	}
	// A secret goes only where the operator said.
	for _, key := range []string{"a", "k"} {
		s.want(http.StatusBadRequest, key, "POST", "/v1/sandboxes", egress(`{"secret":"gh","domain":"evil.com"}`))
	}
	if node.created != before || node.pushes != 0 {
		t.Error("a refused request got to the node")
	}

	// A key without a policy may name any, and mix them with values.
	id = s.make("a", egress(`{"domain":"z.org","header":"X","value":"v"},{"secret":"other","allow_http":true},{"secret":"gh"}`))
	if got := node.creds(id); got != "z.org X v, y.org Authorization v2, x.org Authorization v1" {
		t.Errorf("the node got %q", got)
	}
	if c := node.policy(id).Credentials; c[0].AllowHTTP || !c[1].AllowHTTP || c[2].AllowHTTP {
		t.Errorf("allow_http moved: %+v", c)
	}
	s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes", egress(`{"secret":"none"}`))
	s.want(http.StatusNotFound, "k", "GET", "/v1/sandboxes/"+id, "")
}

// Another owner's secret of that name is not this one's.
func TestSecretOfAnotherOwner(t *testing.T) {
	s, _ := secretServer(t, store.NewMemory())
	s.putSecret("gh", "x.org", "v1")
	if _, err := s.CreateAPIKey(t.Context(), "b", "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.secrets(t.Context(), "b", []string{"gh"}); err == nil {
		t.Error("found")
	}
	// Nor when who writes in the database gives it to them, or sends it elsewhere.
	all, _ := s.cfg.Store.ListSecrets(t.Context(), "a")
	for name, change := range map[string]func(*store.Secret){
		"owner":     func(s *store.Secret) { s.OwnerID = "b" },
		"name":      func(s *store.Secret) { s.Name = "x" },
		"config":    func(s *store.Secret) { s.Config = strings.Replace(s.Config, "x.org", "evil.com", 1) },
		"no config": func(s *store.Secret) { s.Config = "" },
	} {
		sec := all[0]
		change(&sec)
		if _, _, err := openSecret(s.secretKey, sec); err == nil {
			t.Errorf("%s changed in the database: accepted", name)
		}
	}
	if _, c, err := openSecret(s.secretKey, all[0]); err != nil || len(c) != 1 || c[0].Value != "v1" {
		t.Errorf("as stored: %v %v", c, err)
	}
}

func TestSecretsLive(t *testing.T) {
	s, node := secretServer(t, store.NewMemory())
	s.putSecret("gh", "x.org", "v1")
	s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org", "y.org"), Secrets: []string{"gh"}}, "")
	id := s.make("k", `{}`)
	url := "/v1/sandboxes/" + id + "/egress"

	s.want(http.StatusOK, "k", "PATCH", url, `{"allow_domains":["x.org"]}`)
	if got := node.creds(id); got != "x.org Authorization v1" {
		t.Errorf("a narrower allowlist left %q", got)
	}
	s.want(http.StatusOK, "k", "PATCH", url, `{"credentials":[{"secret":"gh"}]}`)
	s.want(http.StatusOK, "k", "PATCH", url, `{"credentials":[]}`)
	if got := node.creds(id); got != "" {
		t.Errorf("given up, still has %q", got)
	}
	s.want(http.StatusForbidden, "k", "PATCH", url, `{"credentials":[{"secret":"gh"}]}`) // like any other egress
	s.want(http.StatusNoContent, "a", "PUT", url, `{"allow_domains":["x.org"],"credentials":[{"secret":"gh"}]}`)
	if got := node.creds(id); got != "x.org Authorization v1" {
		t.Errorf("PUT by name gave %q", got)
	}

	// A new value gets to a live sandbox when an admin key names it again.
	s.putSecret("gh", "x.org", "v2")
	if got := node.creds(id); got != "x.org Authorization v1" {
		t.Errorf("changed by itself to %q", got)
	}
	s.want(http.StatusOK, "a", "PATCH", url, `{"credentials":[{"secret":"gh"}]}`)
	if got := node.creds(id); got != "x.org Authorization v2" {
		t.Errorf("PATCH by name gave %q", got)
	}
}

func TestForkWithSecrets(t *testing.T) {
	st := store.NewMemory()
	s, node := secretServer(t, st)
	s.putSecret("gh", "x.org", "v1")
	policy := &proto.KeyPolicy{Egress: allow("x.org"), Secrets: []string{"gh"}}
	s.addKey("k", policy, "")
	id := s.make("k", `{}`)
	fork := func(key string) string {
		var sb proto.Sandbox
		json.Unmarshal([]byte(s.want(http.StatusCreated, key, "POST", "/v1/sandboxes/"+id+"/fork", `{}`)), &sb)
		return node.creds(sb.ID)
	}
	if got := fork("k"); got != "x.org Authorization v1" {
		t.Errorf("fork has %q", got)
	}
	s.putSecret("gh", "x.org", "v2")
	if got := fork("k"); got != "x.org Authorization v2" {
		t.Errorf("fork after a change has %q", got)
	}
	// Taken from the key, a copy can't carry it on.
	policy.Secrets = nil
	enc, err := EncodeKeyPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAPIKeyPolicy(t.Context(), "keyk", enc); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusForbidden, "k", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
}

type noSecretsStore struct{ *store.Memory }

func (noSecretsStore) ListSecrets(context.Context, string) ([]store.Secret, error) {
	return nil, errDisk
}

// Without a secret it should have, a sandbox isn't started, and the answer says
// which one is missing.
func TestSecretThatCantBeUsed(t *testing.T) {
	policy := &proto.KeyPolicy{Egress: allow("x.org"), Secrets: []string{"gh"}}
	refused := func(s *testServer, node *policyNode, code int) {
		t.Helper()
		body := s.want(code, "k", "POST", "/v1/sandboxes", `{}`)
		if code == http.StatusConflict {
			text, failed := s.tool("k", "/mcp", "create_sandbox", `{}`)
			if !failed || !strings.Contains(text, `"gh"`) || !strings.Contains(body, "gh") {
				t.Errorf("the answers don't name it: %s, %s", body, text)
			}
		}
		if node.created != 0 {
			t.Error("a sandbox was started")
		}
	}

	st := store.NewMemory()
	s, node := secretServer(t, st)
	s.addKey("k", policy, "")
	refused(s, node, http.StatusConflict) // not there

	sec, err := SealSecret("another cluster secret", "a", "gh", SecretConfig{Bindings: []Binding{to("x.org", "X", "")}}, "v")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(t.Context(), sec); err != nil {
		t.Fatal(err)
	}
	refused(s, node, http.StatusConflict) // can't be read

	s, node = secretServer(t, noSecretsStore{store.NewMemory()})
	s.addKey("k", policy, "")
	refused(s, node, http.StatusServiceUnavailable)
	s.addKey("plain", &proto.KeyPolicy{Egress: allow("x.org")}, "")
	s.make("plain", `{}`) // no secrets, nothing to read
}

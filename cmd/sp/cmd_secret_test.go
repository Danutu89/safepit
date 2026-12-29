package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func secretCmd(t *testing.T, in string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLI(t, in, func() error { return cmdSecret(args) })
}

// secretDir returns a data dir as a server leaves it, with a cluster secret.
func secretDir(t *testing.T) string {
	t.Helper()
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cluster-secret"), []byte("cluster-one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func secretsIn(t *testing.T, dir string) []store.Secret {
	t.Helper()
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	all, err := st.ListSecrets(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// A secret stored next to a running server is used by the sandboxes of the keys
// that name it, a new value by the ones made after it.
func TestSecretCommand(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header.Get("X-Key") }))
	defer up.Close()
	dir := t.TempDir()
	a := startOn(t, dir, "sqlite")
	admin, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	all, err := a.Store.ListAPIKeys(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatalf("keys: %d %v", len(all), err)
	}
	owner := "--owner=" + all[0].OwnerID

	const first, second = "find-me-first", "find-me-second"
	out, stderr, err := secretCmd(t, first+"\n", "set", "site", "--domain=127.0.0.1", "--header=X-Key", owner, "--data-dir="+dir)
	if err != nil || stderr != "" || !strings.Contains(out, "stored secret site") || strings.Contains(out, first) {
		t.Fatalf("set: %q %q %v", out, stderr, err)
	}
	uses := func(want string) {
		t.Helper()
		sb, err := admin.CreateSandbox(t.Context(), proto.CreateSandboxRequest{Egress: &proto.EgressPolicy{
			AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool),
			Credentials: []proto.Credential{{Secret: "site", AllowHTTP: true}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		res, err := admin.Exec(t.Context(), sb.ID, proto.ExecRequest{Shell: `printf %s "$HTTP_PROXY"`})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := url.Parse(res.Stdout)
		if err != nil || proxy.Host == "" {
			t.Fatalf("HTTP_PROXY = %q", res.Stdout)
		}
		hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}, Timeout: 10 * time.Second}
		resp, err := hc.Get(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("egress: %d", resp.StatusCode)
		}
		if h := <-got; h != want {
			t.Errorf("the site got %q, want %q", h, want)
		}
	}
	uses(first)
	if _, _, err := secretCmd(t, second, "set", "site", owner, "--data-dir="+dir); err != nil {
		t.Fatalf("a new value, without saying again where it goes: %v", err)
	}
	uses(second)

	out, _, err = secretCmd(t, "", "ls", "--data-dir="+dir)
	row := regexp.MustCompile(`(?m)^site +` + all[0].OwnerID + ` +127\.0\.0\.1 +X-Key +raw +- +\S+Z +\S+Z$`)
	if err != nil || !row.MatchString(out) || strings.Contains(out, "find-me") {
		t.Errorf("ls: %v\n%s", err, out)
	}
	if _, _, err := secretCmd(t, "", "rm", "site", owner, "--data-dir="+dir); err == nil || !strings.Contains(err.Error(), "used by 2 sandboxes") {
		t.Errorf("rm of one in use: %v", err)
	}
	if _, _, err := secretCmd(t, "", "rm", "site", owner, "--force", "--data-dir="+dir); err != nil {
		t.Fatal(err)
	}
	if out, _, err := secretCmd(t, "", "ls", "--data-dir="+dir); err != nil || strings.Count(out, "\n") != 1 {
		t.Errorf("ls after rm: %v\n%s", err, out)
	}
}

func TestSecretValueFromStdin(t *testing.T) {
	dir := secretDir(t)
	for in, want := range map[string]string{
		"Bearer a":     "Bearer a",
		"Bearer a\n":   "Bearer a",
		"Bearer a\r\n": "Bearer a",
		"Bearer a \n":  "Bearer a ",
	} {
		if v, _, err := runValue(t, in); err != nil || v != want {
			t.Errorf("%q: %q %v", in, v, err)
		}
	}
	for name, in := range map[string]string{
		"nothing": "", "an empty line": "\n", "two lines": "find-me\nfind-me\n", "too much": strings.Repeat("find-me", maxSecretBytes/7+1),
	} {
		_, _, err := secretCmd(t, in, "set", "s", "--domain=a.test", "--header=X-Key", "--data-dir="+dir)
		if err == nil || strings.Contains(err.Error(), "find-me") {
			t.Errorf("%s: %.200v", name, err)
		}
	}
	if left := secretsIn(t, dir); len(left) != 0 {
		t.Errorf("refused and stored: %d", len(left))
	}
}

func runValue(t *testing.T, in string) (value, stderr string, err error) {
	t.Helper()
	_, stderr, err = runCLI(t, in, func() (err error) { value, err = readSecretValue(); return err })
	return value, stderr, err
}

func TestSecretErrors(t *testing.T) {
	dir := secretDir(t)
	const value = "find-me"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "usage: sp secret set"},
		{[]string{"add"}, `unknown secret command "add"`},
		{[]string{"set"}, "usage: sp secret set"},
		{[]string{"set", "s", value, "--domain=a.test", "--header=X"}, "read from stdin"},
		{[]string{"set", "s"}, "needs --provider, --bind, or --domain and --header"},
		{[]string{"set", "s", "--domain=a.test"}, "needs --provider, --bind, or --domain and --header"},
		{[]string{"set", "s", "--domain=*", "--header=X"}, "domain"},
		{[]string{"set", "s", "--domain=a.test", "--header=X Y"}, "header"},
		{[]string{"set", "a b", "--domain=a.test", "--header=X"}, "name"},
		{[]string{"set", "s", "--provider=nope"}, `no provider "nope"`},
		{[]string{"set", "s", "--provider=openai", "--bind=a.test=X"}, "without --bind"},
		{[]string{"set", "s", "--bind=a.test=X", "--domain=b.test"}, "either --bind or"},
		{[]string{"set", "s", "--bind=a.test"}, "want HOST=HEADER"},
		{[]string{"set", "s", "--bind=a.test=X:"}, "want HOST=HEADER"},
		{[]string{"set", "s", "--bind=a.test=X:hex"}, `unknown format "hex"`},
		{[]string{"set", "s", "--bind=a.test=X:basic"}, "user:password"},
		{[]string{"set", "s", "--bind=a.test=X", "--env=A B"}, "name of a variable"},
		{[]string{"set", "s", "--bind=a.test=X", "--placeholder=p"}, "needs a variable"},
		{[]string{"set", "s", "--bind=a.test=X", "--env=K", "--placeholder=sk_" + value}, "the sandbox can read the placeholder"},
		{[]string{"set", "s", "--domain=a.test", "--header=X", "--owner="}, "--owner"},
		{[]string{"set", "s", "--domain=a.test", "--header=X", "--store=memory"}, "only exists inside the server"},
		{[]string{"rm"}, "usage: sp secret rm"},
		{[]string{"rm", "s"}, `owner "dev" has no secret "s"`},
	} {
		args := tc.args
		if len(args) > 0 {
			args = append(args, "--data-dir="+dir)
		}
		_, _, err := secretCmd(t, value, args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), value) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	if left := secretsIn(t, dir); len(left) != 0 {
		t.Errorf("refused and stored: %d", len(left))
	}
}

// The command never makes the cluster secret: the server may have another.
func TestSecretNeedsTheClusterSecret(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	dir := t.TempDir()
	set := []string{"set", "s", "--domain=a.test", "--header=X", "--data-dir=" + dir}
	if _, _, err := secretCmd(t, "v", set...); err == nil || !strings.Contains(err.Error(), "SAFEPIT_CLUSTER_SECRET") {
		t.Fatalf("without one: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "from-env")
	if _, stderr, err := secretCmd(t, "v", set...); err != nil || stderr != "" {
		t.Fatalf("from the environment: %q %v", stderr, err)
	}
	if all := secretsIn(t, dir); len(all) != 1 || !gateway.CanReadSecret("from-env", all[0]) || gateway.CanReadSecret("other", all[0]) {
		t.Fatalf("not under the secret of the environment: %d", len(all))
	}
	// Said when the ones already there are under another.
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "other")
	set[1] = "s2"
	if _, stderr, err := secretCmd(t, "v", set...); err != nil || !strings.Contains(stderr, "1 other secrets") {
		t.Errorf("under another: %q %v", stderr, err)
	}
}

// Like a key, a secret made before the import of state.json would prevent it.
func TestSecretWaitsForStateImport(t *testing.T) {
	dir := secretDir(t)
	legacy := filepath.Join(dir, "state.json")
	m, err := store.OpenFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CreateAPIKey(t.Context(), store.APIKey{ID: "k1", OwnerID: "o1", Hash: "h"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := secretCmd(t, "v", "set", "s", "--domain=a.test", "--header=X", "--data-dir="+dir); err == nil || !strings.Contains(err.Error(), "secret set: "+legacy) {
		t.Errorf("%v", err)
	}
}

func TestKeySecrets(t *testing.T) {
	dir := secretDir(t)
	data := "--data-dir=" + dir
	for _, args := range [][]string{{"gh"}, {"npm"}, {"theirs", "--owner=other"}} {
		if _, _, err := secretCmd(t, "v", append(append([]string{"set"}, args...), "--domain=a.test", "--header=X", data)...); err != nil {
			t.Fatal(err)
		}
	}
	out, _, err := key(t, "create", "--secret=gh, npm", "--secret=gh", data)
	if err != nil {
		t.Fatal(err)
	}
	id := field(t, out, "id")
	want := func(policy string) {
		t.Helper()
		if got := policyOf(t, dir, id); got != policy {
			t.Errorf("policy %q, want %q", got, policy)
		}
	}
	want("allow=server-default secret=gh,npm")
	for _, name := range []string{"nope", "theirs"} {
		for _, args := range [][]string{{"create"}, {"set", id}} {
			if _, _, err := key(t, append(args, "--secret="+name, data)...); err == nil || !strings.Contains(err.Error(), `has no secret "`+name+`"`) {
				t.Errorf("%v with %s: %v", args, name, err)
			}
		}
	}
	want("allow=server-default secret=gh,npm")
	if _, _, err := key(t, "set", id, "--max-concurrent=2", data); err != nil {
		t.Fatal(err)
	}
	want("allow=server-default max-concurrent=2 secret=gh,npm")

	// A secret in use stays, unless told otherwise.
	if _, _, err := secretCmd(t, "", "rm", "gh", data); err == nil || !strings.Contains(err.Error(), id) || len(secretsIn(t, dir)) != 3 {
		t.Errorf("rm of one in use: %v", err)
	}
	if _, _, err := secretCmd(t, "", "rm", "gh", "--force", data); err != nil || len(secretsIn(t, dir)) != 2 {
		t.Errorf("rm --force: %v", err)
	}
	if _, _, err := key(t, "set", id, "--secret=", data); err != nil {
		t.Fatal(err)
	}
	want("allow=server-default max-concurrent=2")
	if _, _, err := secretCmd(t, "", "rm", "npm", data); err != nil {
		t.Errorf("rm of one no longer in use: %v", err)
	}

	// Nor does a revoked key use one.
	out, _, err = key(t, "create", "--owner=other", "--secret=theirs", data)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := key(t, "revoke", field(t, out, "id"), data); err != nil {
		t.Fatal(err)
	}
	if _, _, err := secretCmd(t, "", "rm", "theirs", "--owner=other", data); err != nil {
		t.Errorf("rm after its key was revoked: %v", err)
	}
}

// configOf returns what is stored about the only secret there.
func configOf(t *testing.T, dir string) string {
	t.Helper()
	all := secretsIn(t, dir)
	if len(all) != 1 || !gateway.CanReadSecret("cluster-one", all[0]) {
		t.Fatalf("stored: %d", len(all))
	}
	return all[0].Config
}

func TestSecretProviders(t *testing.T) {
	for name := range gateway.SecretProviders {
		dir := secretDir(t)
		if _, _, err := secretCmd(t, "find-me", "set", "k", "--provider="+name, "--data-dir="+dir); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c := configOf(t, dir); !strings.Contains(c, gateway.DefaultPlaceholder) || strings.Contains(c, "find-me") {
			t.Errorf("%s: %s", name, c)
		}
	}
	dir := secretDir(t)
	if _, _, err := secretCmd(t, "v", "set", "gh", "--provider=github", "--env=TOKEN", "--data-dir="+dir); err != nil {
		t.Fatal(err)
	}
	out, _, err := secretCmd(t, "", "ls", "--data-dir="+dir)
	if err != nil || !regexp.MustCompile(`(?m)^gh +dev +api\.github\.com +Authorization +bearer +TOKEN `).MatchString(out) ||
		!regexp.MustCompile(`(?m)^gh +dev +github\.com +Authorization +basic:x-access-token +TOKEN `).MatchString(out) {
		t.Errorf("ls: %v\n%s", err, out)
	}
}

// What a flag doesn't say stays as it was, and every change takes the value.
func TestSecretSetKeepsTheRest(t *testing.T) {
	dir := secretDir(t)
	set := func(want string, args ...string) {
		t.Helper()
		if _, _, err := secretCmd(t, "v1", append([]string{"set", "s", "--data-dir=" + dir}, args...)...); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		if got := configOf(t, dir); got != want {
			t.Errorf("%q: %s, want %s", args, got, want)
		}
	}
	const a, b = `{"domain":"a.test","header":"X","format":"raw"}`, `{"domain":"b.test","header":"Y","format":"bearer"}`
	const env = `,"env":["K","L"],"placeholder":"sk_test_x"}`
	set(`{"bindings":[`+a+`,`+b+`]`+env, "--bind=a.test=X", "--bind=b.test=Y:bearer", "--env=K,L", "--placeholder=sk_test_x")
	set(`{"bindings":[` + a + `,` + b + `]` + env)
	set(`{"bindings":[`+b+`]`+env, "--bind=b.test=Y:bearer")
	set(`{"bindings":[{"domain":"c.test","header":"Y","format":"bearer"}]`+env, "--domain=c.test")
	set(`{"bindings":[{"domain":"c.test","header":"Y","format":"bearer"}]}`, "--env=")

	before := secretsIn(t, dir)[0]
	if _, _, err := secretCmd(t, "", "set", "s", "--bind=evil.test=X", "--data-dir="+dir); err == nil {
		t.Error("a new destination without the value")
	}
	if after := secretsIn(t, dir)[0]; after != before {
		t.Errorf("refused and changed: %+v", after)
	}
	// A destination changed in the database is not one to send a new value to.
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	before.Config = strings.Replace(before.Config, "c.test", "evil.test", 1)
	err = st.PutSecret(t.Context(), before)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := secretCmd(t, "v2", "set", "s", "--data-dir="+dir); err == nil || !strings.Contains(err.Error(), "say again where it goes") {
		t.Errorf("over a changed row: %v", err)
	}
}

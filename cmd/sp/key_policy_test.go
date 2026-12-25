package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestAllowFlags(t *testing.T) {
	coding := []string{"registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "github.com", "api.github.com", "codeload.github.com"}
	for _, tc := range []struct {
		args    []string
		want    []string // nil = not given
		wantErr string
	}{
		{args: nil},
		{args: []string{"--allow="}, want: []string{}},
		{args: []string{"--allow=b.test, a.test", "--allow=*.c.test"}, want: []string{"b.test", "a.test", "*.c.test"}},
		{args: []string{"--allow=a.test,A.test.,a.test,,"}, want: []string{"a.test"}},
		{args: []string{"--preset=coding"}, want: coding},
		{args: []string{"--preset=coding", "--allow=a.test,github.com"}, want: []string{"a.test", "github.com", "registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "api.github.com", "codeload.github.com"}},
		{args: []string{"--preset=anthropic", "--preset=openai", "--preset=gemini"}, want: []string{"api.anthropic.com", "api.openai.com", "generativelanguage.googleapis.com"}},
		{args: []string{"--allow=https://a.test"}, wantErr: "is not a host"},
		{args: []string{"--allow=a.test:443"}, wantErr: "is not a host"},
		{args: []string{"--preset=games"}, wantErr: `no preset "games" (want agy-sub, anthropic, claude-sub, codex-sub, coding, coding-agent, copilot-sub, gemini, openai, openrouter)`},
		{args: []string{"--preset="}, wantErr: "no preset"},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var a allowFlags
		a.register(fs, "hosts")
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		got, err := a.domains()
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q: %v, want %q", tc.args, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got == nil || a.given() != (tc.want != nil) || !slices.Equal(got, tc.want) {
			t.Errorf("%q: given %v, %q, %v; want %q", tc.args, a.given(), got, err, tc.want)
		}
	}
}

func TestPolicyText(t *testing.T) {
	for want, p := range map[string]*proto.KeyPolicy{
		"none":                 nil,
		"allow=server-default": {},
		"allow=nothing":        {Egress: &proto.EgressPolicy{}},
		"allow=a.test,*.b.test max-concurrent=3 idle-pause=10m idle-delete=1h max-ttl=24h": {
			Egress: &proto.EgressPolicy{AllowDomains: []string{"a.test", "*.b.test"}}, MaxConcurrent: 3, IdlePauseSec: 600, IdleDeleteSec: 3600, MaxTTLSec: 86400},
		"allow=server-default secret=gh,npm":                                   {Secrets: []string{"gh", "npm"}},
		"allow=server-default idle-pause=1m30s idle-delete=1h0m5s max-ttl=10s": {IdlePauseSec: 90, IdleDeleteSec: 3605, MaxTTLSec: 10},
	} {
		if got := policyText(p); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	for _, stored := range []string{"{", `{"unknown":1}`} {
		if got := storedPolicyText(stored); got != "unreadable" {
			t.Errorf("%s: %q", stored, got)
		}
	}
}

// policyOf returns the policy column of the key in `sp key ls`.
func policyOf(t *testing.T, dir, id string) string {
	t.Helper()
	out, _, err := key(t, "ls", "--data-dir="+dir)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^` + id + ` .*Z +\S+ +\S+ +(\S.*)$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no row for %s", id)
	}
	return m[1]
}

// The limits of a key are set, changed and removed on the store of a running
// server, which follows them at once.
func TestKeyLimits(t *testing.T) {
	setupTestHome(t)
	dir := t.TempDir()
	a := startOn(t, dir, "sqlite")
	out, _, err := key(t, "create", "--data-dir="+dir, "--allow=a.test,*.b.test", "--max-concurrent=1", "--max-ttl=2h")
	if err != nil {
		t.Fatal(err)
	}
	plain, id := field(t, out, "key"), field(t, out, "id")
	const first = "allow=a.test,*.b.test max-concurrent=1 max-ttl=2h"
	if got := field(t, out, "policy"); got != first {
		t.Fatalf("create: %q", got)
	}
	if got := policyOf(t, dir, id); got != first {
		t.Fatalf("ls: %q", got)
	}
	ctx := context.Background()
	c, err := cliNewClient(a.URL, plain)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := c.CreateSandbox(ctx, proto.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if sb.ExpiresAt == nil || time.Until(*sb.ExpiresAt) > 2*time.Hour {
		t.Errorf("--max-ttl is not followed: %v", sb.ExpiresAt)
	}
	if info, err := c.GetEgress(ctx, sb.ID); err != nil || !slices.Equal(info.AllowDomains, []string{"a.test", "*.b.test"}) {
		t.Errorf("the sandbox did not get the key's allowlist: %+v %v", info, err)
	}
	if _, err := c.CreateSandbox(ctx, proto.CreateSandboxRequest{}); err == nil {
		t.Error("--max-concurrent=1 let a second sandbox start")
	}

	set := func(want string, args ...string) (stderr string) {
		t.Helper()
		line := append([]string{"set", "--data-dir=" + dir}, args...)
		if args[0] == id { // all the flags go on one side of it
			line = append(append([]string{"set"}, args...), "--data-dir="+dir)
		}
		out, stderr, err := key(t, line...)
		if err != nil || out != "policy of "+id+": "+want+"\n" {
			t.Fatalf("set %q: %q %v, want %q", args, out, err, want)
		}
		if got := policyOf(t, dir, id); got != want {
			t.Fatalf("set %q: ls says %q, want %q", args, got, want)
		}
		return stderr
	}
	set("allow=a.test,*.b.test max-concurrent=2 max-ttl=2h", id, "--max-concurrent=2")
	if _, err := c.CreateSandbox(ctx, proto.CreateSandboxRequest{}); err != nil {
		t.Errorf("the new limit is not followed: %v", err)
	}
	set("allow=a.test,*.b.test max-concurrent=2 idle-pause=10m idle-delete=1h", "--max-ttl=0", "--idle-pause=10m", "--idle-delete=60m", id)
	set("allow=nothing max-concurrent=2 idle-pause=10m idle-delete=1h", id, "--allow", "")
	set("allow=server-default max-concurrent=2 idle-pause=10m idle-delete=1h", id, "--allow-default")
	set("allow=server-default", id, "--max-concurrent=0", "--idle-pause=0", "--idle-delete=0")
	if stderr := set("none", id, "--no-policy"); !strings.Contains(stderr, "no limits now") {
		t.Errorf("--no-policy does not warn: %q", stderr)
	}
	set("allow=c.test", id, "--allow=c.test")
}

// Any limit, 0 too, makes the key a restricted one.
func TestKeyCreateWithAZeroLimitIsRestricted(t *testing.T) {
	dir := t.TempDir()
	out, _, err := key(t, "create", "--data-dir="+dir, "--max-concurrent=0")
	if err != nil || field(t, out, "policy") != "allow=server-default" {
		t.Fatalf("--max-concurrent=0: %v", err)
	}
	if out, _, err = key(t, "create", "--data-dir="+dir); err != nil || strings.Contains(out, "policy:") {
		t.Fatalf("a key without limits: %v", err)
	}
}

// What the flags don't name stays, and what can't be read isn't replaced.
func TestKeySetKeepsTheRest(t *testing.T) {
	dir := t.TempDir()
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, now := t.Context(), time.Now()
	const full = `{"egress":{"allow_domains":["a.test"],"block_private":false,"upgrade_https":["a.test"]},"idle_pause_sec":60}`
	for _, k := range []store.APIKey{
		{ID: "full", Policy: full},
		{ID: "broken", Policy: `{"from_a_newer_version":1}`},
		{ID: "revoked", RevokedAt: &now},
		{ID: "bound", SandboxID: "sb1"},
	} {
		k.OwnerID, k.Hash, k.CreatedAt = "dev", "h"+k.ID, now
		if err := st.CreateAPIKey(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	policy := func(id string) string {
		t.Helper()
		k, err := st.GetAPIKey(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return k.Policy
	}
	if _, _, err := key(t, "set", "full", "--allow=b.test", "--data-dir="+dir); err != nil {
		t.Fatal(err)
	}
	var got proto.KeyPolicy
	if err := json.Unmarshal([]byte(policy("full")), &got); err != nil {
		t.Fatal(err)
	}
	if e := got.Egress; e == nil || !slices.Equal(e.AllowDomains, []string{"b.test"}) || e.BlockPrivate == nil || *e.BlockPrivate || len(e.UpgradeHTTPS) != 1 || got.IdlePauseSec != 60 {
		t.Errorf("--allow changed more than the allowlist: %s", policy("full"))
	}
	for id, want := range map[string]string{"broken": "can't be read", "revoked": "is revoked", "bound": "the API key that made it"} {
		before := policy(id)
		if _, _, err := key(t, "set", id, "--max-ttl=1h", "--data-dir="+dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", id, err, want)
		}
		if policy(id) != before {
			t.Errorf("%s was changed", id)
		}
	}
	if _, _, err := key(t, "set", "broken", "--no-policy", "--data-dir="+dir); err != nil || policy("broken") != "" {
		t.Errorf("--no-policy on limits that can't be read: %v", err)
	}
}

func TestKeyLimitErrors(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"set"}, "usage: sp key set"},
		{[]string{"set", "id1"}, "usage: sp key set"},
		{[]string{"set", "--max-ttl=1h"}, "usage: sp key set"},
		{[]string{"set", "key_nope", "--max-ttl=1h"}, `no API key "key_nope"`},
		{[]string{"set", "id1", "--no-policy", "--max-ttl=1h"}, "--no-policy"},
		{[]string{"set", "id1", "--no-policy", "--allow-default"}, "--no-policy"},
		{[]string{"set", "id1", "--allow-default", "--allow=a.test"}, "--allow-default"},
		{[]string{"set", "id1", "--allow-default", "--preset=coding"}, "--allow-default"},
		{[]string{"set", "id1", "--max-concurrent=-1"}, "must not be negative"},
		{[]string{"create", "--max-concurrent=-1"}, "must not be negative"},
		{[]string{"create", "--idle-pause=-1s"}, "--idle-pause must not be negative"},
		{[]string{"create", "--idle-delete=-1s"}, "--idle-delete must not be negative"},
		{[]string{"create", "--max-ttl=-1s"}, "--max-ttl must not be negative"},
		{[]string{"create", "--max-ttl=500ms"}, "whole seconds"},
		{[]string{"create", "--max-ttl=1000000h"}, "max_ttl_sec"},
		{[]string{"create", "--allow=https://a.test"}, "is not a host"},
		{[]string{"create", "--preset=games"}, "no preset"},
	} {
		if _, _, err := key(t, append(tc.args, "--data-dir="+dir)...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	if out, _, err := key(t, "ls", "--data-dir="+dir); err != nil || strings.Count(out, "\n") > 1 {
		t.Errorf("a refused command made a key: %v", err)
	}
}

// A token for one sandbox is no way in once the keys are gone.
func TestRevokeWarningIgnoresSandboxTokens(t *testing.T) {
	dir := t.TempDir()
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []store.APIKey{{ID: "k1"}, {ID: "bound", SandboxID: "sb1"}} {
		k.OwnerID, k.Hash, k.CreatedAt = "dev", "h"+k.ID, time.Now()
		if err := st.CreateAPIKey(t.Context(), k); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	if _, stderr, err := key(t, "revoke", "k1", "--data-dir="+dir); err != nil || !strings.Contains(stderr, "no active API key") {
		t.Errorf("no warning: %q %v", stderr, err)
	}
}

// The allowlist of a live sandbox, from `sp create` and `sp firewall`.
func TestFirewallCommand(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t, "--allow=a.test,*.b.test")
	c, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	creds := []proto.Credential{{Domain: "a.test", Header: "X-Test", Value: "test-value-marker"}}
	if _, err := c.PatchEgress(t.Context(), id, proto.EgressPatch{Credentials: &creds}); err != nil {
		t.Fatal(err)
	}
	firewall := func(args ...string) (stdout, stderr string, err error) {
		t.Helper()
		return runCLI(t, "", func() error { return cmdFirewall(args) })
	}
	allowed := func(args ...string) string {
		t.Helper()
		out, stderr, err := firewall(args...)
		if err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		if strings.Contains(out+stderr, "test-value-marker") || !strings.Contains(out, "a.test (X-Test)") {
			t.Fatalf("%q: the credential is shown whole, or lost", args)
		}
		m := regexp.MustCompile(`(?m)^allow: +(.*)$`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("%q: no allowlist in %q", args, out)
		}
		return m[1]
	}
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"get", id}, "a.test, *.b.test"},
		{[]string{"set", id, "--add=c.test,A.test"}, "a.test, *.b.test, c.test"},
		{[]string{"set", "--remove=C.test", "--add", "d.test", id}, "a.test, *.b.test, d.test"},
		{[]string{"set", id, "--preset=coding", "--allow=a.test"}, "a.test, registry.npmjs.org, pypi.org, files.pythonhosted.org, github.com, api.github.com, codeload.github.com"},
		{[]string{"set", id, "--allow="}, "nothing"},
		{[]string{"set", id, "--allow=a.test"}, "a.test"},
	} {
		if got := allowed(step.args...); got != step.want {
			t.Fatalf("%q: %q, want %q", step.args, got, step.want)
		}
		if got := allowed("get", id); got != step.want {
			t.Fatalf("get after %q: %q, want %q", step.args, got, step.want)
		}
	}

	out, _, err := firewall("get", "--json", id)
	var info proto.EgressInfo
	if err != nil || json.Unmarshal([]byte(out), &info) != nil || !slices.Equal(info.AllowDomains, []string{"a.test"}) || len(info.Credentials) != 1 {
		t.Errorf("get --json: %q %v", out, err)
	}

	// Taking off a host that another entry covers doesn't close it.
	if _, _, err := firewall("set", id, "--allow=*.b.test,x.b.test"); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := firewall("set", id, "--remove=x.b.test"); err != nil || !strings.Contains(stderr, "x.b.test is still allowed") {
		t.Errorf("no warning: %q %q %v", out, stderr, err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "usage: sp firewall"},
		{[]string{"open"}, `unknown firewall command "open"`},
		{[]string{"get"}, "usage: sp firewall get"},
		{[]string{"get", id, "more"}, "unexpected argument"},
		{[]string{"get", "sbmissing"}, "not found"},
		{[]string{"set", id}, "usage: sp firewall set"},
		{[]string{"set", "--allow=a.test"}, "usage: sp firewall set"},
		{[]string{"set", id, "--allow=a.test", "--add=b.test"}, "one or the other"},
		{[]string{"set", id, "--preset=coding", "--remove=b.test"}, "one or the other"},
		{[]string{"set", id, "--add="}, "need a host"},
		{[]string{"set", id, "--add=http://a.test"}, "--add: "},
		{[]string{"set", id, "--remove=y.b.test"}, "nothing was changed"},
		{[]string{"set", id, "--add=z.test", "--remove=nope.test"}, "nothing was changed"},
		{[]string{"set", "sbmissing", "--add=a.test"}, "not found"},
	} {
		if _, _, err := firewall(tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	if info, err := c.GetEgress(t.Context(), id); err != nil || !slices.Equal(info.AllowDomains, []string{"*.b.test"}) {
		t.Errorf("a refused command changed the allowlist: %q %v", info.AllowDomains, err)
	}
}

// A restricted key can close a host with the CLI, and not open one.
func TestFirewallWithARestrictedKey(t *testing.T) {
	setupTestHome(t)
	dir := t.TempDir()
	a := startOn(t, dir, "sqlite")
	out, _, err := key(t, "create", "--data-dir="+dir, "--allow=a.test,b.test")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAFEPIT_URL", a.URL)
	t.Setenv("SAFEPIT_API_KEY", field(t, out, "key"))
	run := func(fn func([]string) error, args ...string) error {
		_, _, err := runCLI(t, "", func() error { return fn(args) })
		return err
	}
	if err := run(cmdCreate, "--allow=c.test"); err == nil || !strings.Contains(err.Error(), "not allowed (HTTP 403)") || !strings.Contains(err.Error(), "c.test") {
		t.Errorf("create with a wider allowlist: %v", err)
	}
	id := createCLI(t)
	if err := run(cmdFirewall, "set", id, "--add=c.test"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("a wider allowlist: %v", err)
	}
	if err := run(cmdFirewall, "set", id, "--remove=b.test"); err != nil {
		t.Errorf("narrowing: %v", err)
	}
	if err := run(cmdFirewall, "set", id, "--add=b.test"); err == nil {
		t.Error("a host taken off was put back with a restricted key")
	}
}

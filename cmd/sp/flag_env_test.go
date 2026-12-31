package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestUsageHelper is not a test: TestUsageHidesEnvironment runs the test binary
// again with it, as a real `sp` process, because flag errors exit.
func TestUsageHelper(t *testing.T) {
	raw := os.Getenv("SAFEPIT_TEST_USAGE_ARGS")
	if raw == "" {
		t.Skip("helper process of TestUsageHidesEnvironment")
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	os.Args = append([]string{"safepit"}, args...)
	main()
	os.Exit(0)
}

// Help and the error about a mistyped flag end up in terminals, tickets and
// logs: they must not carry what the environment holds.
func TestUsageHidesEnvironment(t *testing.T) {
	const marker = "test-marker-from-env"
	secretEnv := []string{
		"SAFEPIT_JOIN_TOKEN", "SAFEPIT_PREVIEW_SECRET", "SAFEPIT_GATEWAY_URL", "SAFEPIT_ADVERTISE_URL",
		"SAFEPIT_DATABASE_URL", "SAFEPIT_API_KEY", "SAFEPIT_URL",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
	}
	// The variables whose names the help must give instead.
	named := map[string][]string{
		"server": {"SAFEPIT_JOIN_TOKEN", "SAFEPIT_PREVIEW_SECRET", "SAFEPIT_GATEWAY_URL", "SAFEPIT_ADVERTISE_URL", "SAFEPIT_NO_JAILER"},
		"join":   {"SAFEPIT_JOIN_TOKEN", "SAFEPIT_NO_JAILER"},
	}
	for _, cmd := range []string{
		"server", "join", "run", "doctor", "login", "create", "ls", "exec", "cp", "rm",
		"set", "resize", "jobs ls", "jobs logs", "jobs wait", "jobs kill", "skills install",
		"firewall get", "firewall set",
		"key create", "key ls", "key set", "key revoke",
		"secret set", "secret ls", "secret rm",
		"token create", "token ls", "token revoke",
		"node ls", "node rotate", "node revoke", "node sleep-all", "snapshots prune-images", "snapshots prune-templates",
	} {
		for _, arg := range []string{"-h", "--no-such-flag"} {
			t.Run(cmd+" "+arg, func(t *testing.T) {
				t.Parallel()
				args, err := json.Marshal(append(strings.Fields(cmd), arg))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				home := t.TempDir()
				c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageHelper$")
				c.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(args),
					"HOME="+home, "XDG_CONFIG_HOME="+home, "SAFEPIT_DATA_DIR="+home)
				for _, name := range secretEnv {
					c.Env = append(c.Env, name+"="+marker)
				}
				b, err := c.CombinedOutput()
				if ctx.Err() != nil {
					t.Fatalf("did not exit: %s", b)
				}
				out := string(b)
				if arg == "--no-such-flag" {
					// Short: an agent reads all of it.
					if err == nil || !strings.Contains(out, "unknown flag --no-such-flag") || !strings.Contains(out, "sp "+cmd+" -h") || strings.Count(out, "\n") != 1 {
						t.Errorf("want one line about the flag, got %v: %s", err, out)
					}
				} else if err != nil || !strings.Contains(strings.ToLower(out), "usage") {
					t.Fatalf("no usage printed (%v): %s", err, out)
				}
				if strings.Contains(out, marker) {
					t.Errorf("the help prints a value from the environment:\n%s", out)
				}
				for _, name := range named[cmd] {
					if arg == "-h" && !strings.Contains(out, "$"+name) {
						t.Errorf("the help does not name $%s", name)
					}
				}
			})
		}
	}
}

func TestHideEnv(t *testing.T) {
	const name = "SAFEPIT_TEST_ENV_FLAG"
	parse := func(args ...string) string {
		t.Helper()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		v := fs.String("value", os.Getenv(name), "a value")
		hideEnv(fs, "value", name)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return *v
	}
	t.Setenv(name, "")
	if got := parse(); got != "" {
		t.Errorf("nothing set: %q", got)
	}
	t.Setenv(name, "from-env")
	if got := parse(); got != "from-env" {
		t.Errorf("only the variable set: %q", got)
	}
	if got := parse("--value", "from-flag"); got != "from-flag" {
		t.Errorf("the flag must win: %q", got)
	}
	if got := parse("--value", ""); got != "" {
		t.Errorf("an empty flag must win too: %q", got)
	}
}

func TestNoJailerFlag(t *testing.T) {
	parse := func(args ...string) bool {
		t.Helper()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var c commonFlags
		addNodeFlags(fs, &c)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return *c.noJailer
	}
	t.Setenv("SAFEPIT_NO_JAILER", "")
	if parse() {
		t.Error("the jailer must be required by default")
	}
	if !parse("--no-jailer") {
		t.Error("--no-jailer has no effect")
	}
	for v, want := range map[string]bool{"1": true, "true": true, "0": false, "maybe": false} {
		t.Setenv("SAFEPIT_NO_JAILER", v)
		if parse() != want {
			t.Errorf("SAFEPIT_NO_JAILER=%s: %v, want %v", v, !want, want)
		}
	}
	if t.Setenv("SAFEPIT_NO_JAILER", "1"); parse("--no-jailer=false") {
		t.Error("the flag must win over the environment")
	}
}

// Private addresses stay blocked unless the operator of a machine says
// otherwise, on the server and on a joined node.
func TestEgressAllowPrivateFlag(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var c commonFlags
	addNodeFlags(fs, &c)
	if *c.egressPriv {
		t.Error("private addresses are open by default")
	}
	if err := fs.Parse([]string{"--egress-allow-private"}); err != nil || !*c.egressPriv {
		t.Errorf("--egress-allow-private has no effect (%v)", err)
	}

	// `sp run` has one sandbox, so it writes the choice in its policy.
	for _, allow := range []bool{false, true} {
		p := egressPolicy("a.test, b.test", allow)
		if p.PrivateBlocked() == allow || (p.BlockPrivate != nil) != allow || len(p.AllowDomains) != 2 {
			t.Errorf("--egress-allow-private=%v: %+v", allow, p)
		}
	}
	if p := egressPolicy("", true); p != nil {
		t.Errorf("no allowlist, still a policy: %+v", p)
	}
}

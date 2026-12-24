package main

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// adminStore is a SQLite store with two keys, two join tokens and two nodes.
func adminStore(t testing.TB, dir string) {
	t.Helper()
	st, err := store.Open("sqlite:" + filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, now := context.Background(), time.Now().UTC()
	for _, n := range []string{"1", "2"} {
		if err := st.CreateAPIKey(ctx, store.APIKey{ID: "id" + n, OwnerID: "dev", Hash: "k" + n, Prefix: "sp_", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.(store.JoinTokenStore).CreateJoinToken(ctx, store.JoinToken{ID: "id" + n, TokenHash: "t" + n, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertNode(ctx, store.Node{ID: "id" + n, TokenHash: "n" + n, State: "ready", LastHeartbeat: now}); err != nil {
			t.Fatal(err)
		}
	}
}

// touched lists what the commands changed in the store of dir, as
// "<command> <id>", and brings the store back.
func touched(t testing.TB, dir string) []string {
	t.Helper()
	st, err := store.Open("sqlite:" + filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var out []string
	keys, err := st.ListAPIKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.RevokedAt != nil {
			out = append(out, "key revoke "+k.ID)
		}
		if k.Policy != "" {
			out = append(out, "key set "+k.ID)
		}
	}
	tokens, err := st.(store.JoinTokenStore).ListJoinTokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range tokens {
		if k.RevokedAt != nil {
			out = append(out, "token revoke "+k.ID)
		}
	}
	nodes, err := st.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.State == "revoked" {
			out = append(out, "node revoke "+n.ID)
		} else if n.TokenRotate {
			out = append(out, "node rotate "+n.ID)
		}
	}
	st.Close()
	if len(out) > 0 {
		for _, f := range []string{"safepit.db", "safepit.db-wal", "safepit.db-shm"} {
			if err := os.Remove(filepath.Join(dir, f)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		adminStore(t, dir)
	}
	return out
}

// Whatever the order of the arguments, an admin command changes exactly what
// the whole command line says, or refuses and changes nothing: an argument it
// doesn't look at may be the store or the id that was meant.
func TestAdminCommandsUseEveryArgument(t *testing.T) {
	dirs := map[string]string{"a": t.TempDir(), "b": t.TempDir(), "default": t.TempDir()}
	t.Setenv("SAFEPIT_DATA_DIR", dirs["default"])
	for _, d := range dirs {
		adminStore(t, d)
	}
	commands := map[string]func([]string) error{"key revoke": cmdKey, "key set": cmdKey, "token revoke": cmdToken, "node revoke": cmdNode, "node rotate": cmdNode}
	names := []string{"key revoke", "key set", "token revoke", "node revoke", "node rotate"}
	const seed = 1
	rng := rand.New(rand.NewPCG(seed, 0))
	rounds := 150
	if testing.Short() {
		rounds = 30
	}
	accepted := 0
	for i := range rounds {
		name := names[rng.IntN(len(names))]
		var args, ids, where []string
		for range 1 + rng.IntN(3) {
			switch d := []string{"a", "b"}[rng.IntN(2)]; rng.IntN(5) {
			case 0:
				args, where = append(args, "--data-dir="+dirs[d]), append(where, d)
			case 1:
				args, where = append(args, "-data-dir", dirs[d]), append(where, d)
			case 2:
				args, where = append(args, "--store=sqlite:"+filepath.Join(dirs[d], "safepit.db")), append(where, d)
			default:
				id := []string{"id1", "id2"}[rng.IntN(2)]
				args, ids = append(args, id), append(ids, id)
			}
		}
		if name == "key set" { // which has to be told what to change, on the side of the other flags
			if strings.HasPrefix(args[0], "id") {
				args = append(args, "--max-concurrent=7")
			} else {
				args = append([]string{"--max-concurrent=7"}, args...)
			}
		}
		_, _, err := runCLI(t, "", func() error { return commands[name](append(strings.Fields(name)[1:], args...)) })
		got := map[string][]string{}
		for d, dir := range dirs {
			if c := touched(t, dir); len(c) > 0 {
				got[d] = c
			}
		}
		if err != nil {
			if len(got) > 0 {
				t.Fatalf("seed %d round %d: %s %q failed (%v) and still changed %v", seed, i, name, args, err, got)
			}
			if len(ids) == 1 && len(where) <= 1 {
				t.Fatalf("seed %d round %d: %s %q: %v", seed, i, name, args, err)
			}
			continue
		}
		accepted++
		if len(ids) != 1 {
			t.Fatalf("seed %d round %d: %s %q was accepted and changed %v", seed, i, name, args, got)
		}
		if len(where) == 0 {
			where = []string{"default"}
		}
		if len(got) != 1 {
			t.Fatalf("seed %d round %d: %s %q changed %v", seed, i, name, args, got)
		}
		// With several flags, --store wins, then the last --data-dir.
		for d, c := range got {
			if !slices.Contains(where, d) || !slices.Equal(c, []string{name + " " + ids[0]}) {
				t.Fatalf("seed %d round %d: %s %q changed %s: %v", seed, i, name, args, d, c)
			}
			last := where[len(where)-1]
			if !strings.Contains(strings.Join(args, " "), "--store") && d != last {
				t.Fatalf("seed %d round %d: %s %q changed %s, not %s", seed, i, name, args, d, last)
			}
		}
	}
	if accepted < rounds/10 {
		t.Fatalf("only %d of %d command lines were accepted: the test checks too little", accepted, rounds)
	}
}

// The commands without an argument, and the ones that would start something,
// refuse what they don't use instead of running without it.
func TestCommandsRefuseExtraArguments(t *testing.T) {
	const extra = "spj_marker"
	for name, args := range map[string][]string{
		"server word":       {"server", "extra", "--listen=127.0.0.1:0"},
		"server bool":       {"server", "--listen=127.0.0.1:0", "--no-jailer", "false"},
		"join url twice":    {"join", "http://127.0.0.1:1", "--runtime=local", "http://127.0.0.1:2"},
		"join late flag":    {"join", "--runtime=local", "http://127.0.0.1:1", "--data-dir=elsewhere"},
		"join token as arg": {"join", "http://127.0.0.1:1", extra},
		"key ls":            {"key", "ls", "extra", "--data-dir=elsewhere"},
		"key create":        {"key", "create", "extra"},
		"key set":           {"key", "set", "id1", "extra", "--max-ttl=1h"},
		"secret set":        {"secret", "set", "s", extra, "--domain=a.test"},
		"secret ls":         {"secret", "ls", "extra", "--data-dir=elsewhere"},
		"secret rm":         {"secret", "rm", "s", "extra", "--force"},
		"token ls":          {"token", "ls", "extra", "--data-dir=elsewhere"},
		"token create":      {"token", "create", "extra", "--max-uses=1"},
		"node ls":           {"node", "ls", "extra", "--data-dir=elsewhere"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			home := t.TempDir()
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageHelper$")
			c.Dir = home
			c.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(raw),
				"HOME="+home, "XDG_CONFIG_HOME="+home, "SAFEPIT_DATA_DIR="+filepath.Join(home, "data"), "SAFEPIT_JOIN_TOKEN=x")
			b, err := c.CombinedOutput()
			out := string(b)
			if ctx.Err() != nil {
				t.Fatalf("started instead of refusing: %s", out)
			}
			if err == nil || !strings.Contains(out, "unexpected argument") {
				t.Errorf("want a refusal, got %v: %s", err, out)
			}
			if strings.Contains(out, extra) {
				t.Errorf("what may be a join token is repeated: %s", out)
			}
			if left, _ := filepath.Glob(filepath.Join(home, "data", "*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

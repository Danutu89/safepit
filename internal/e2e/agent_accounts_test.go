package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// An agent account from the admin API to where the agent looks for its login,
// in the sandbox, its copy, and one that had none: the token itself is in none
// of them, and not in clear on the disk.
func TestAgentAccountsInRealSandboxes(t *testing.T) {
	const token = "find-the-token-of-the-account"
	dir := t.TempDir()
	a, c := start(t, app.Config{AdminListen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db")})
	secret, prefix := gateway.NewAdminToken()
	if err := a.Store.CreateAdminToken(t.Context(), store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(secret), Prefix: prefix, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	admin := &api{t: t, base: a.AdminURL, key: secret, hc: c.hc}
	key, err := a.Store.LookupAPIKey(context.Background(), store.HashKey(c.key))
	if err != nil {
		t.Fatal(err)
	}
	accounts := "/admin/v1/owners/" + key.OwnerID + "/agent-accounts/"
	for path, body := range map[string]proto.PutAgentAccountRequest{
		"claude/work": {Token: token}, "codex/work": {Token: token, AccountID: "acc", Plan: "plus"},
	} {
		if code := admin.do("PUT", accounts+path, body, nil); code != 201 {
			t.Fatalf("%s: %d", path, code)
		}
	}
	look := func(id string) string {
		t.Helper()
		res, err := c.sandbox(id).Exec(context.Background(), proto.ExecRequest{Shell: `echo "[$CLAUDE_CODE_OAUTH_TOKEN]"; cat ~/.codex/auth.json; env`})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Stdout, token) {
			t.Error("the sandbox can read the token")
		}
		return res.Stdout
	}
	has := func(what, id string) {
		t.Helper()
		if out := look(id); !strings.Contains(out, "["+authbundle.Placeholder+"]") || !strings.Contains(out, `"account_id":"acc"`) {
			t.Errorf("%s has %q", what, out)
		}
	}

	var sb, fork, later proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{AgentAuth: []string{"claude=work", "codex"}}, &sb); code != 201 || len(sb.AgentAccounts) != 2 {
		t.Fatalf("%d %+v", code, sb)
	}
	has("the sandbox", sb.ID)
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{}, &fork); code != 201 {
		t.Fatal(code)
	}
	has("its copy", fork.ID)
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &later); code != 201 {
		t.Fatal(code)
	}
	if out := look(later.ID); strings.Contains(out, authbundle.Placeholder) {
		t.Errorf("one without accounts has %q", out)
	}
	if code := c.do("PUT", "/v1/sandboxes/"+later.ID+"/agent-auth", proto.AgentAuthRequest{AgentAuth: []string{"claude", "codex"}}, nil); code != 200 {
		t.Fatal(code)
	}
	has("one that got them later", later.ID)

	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // sockets, and what ended meanwhile
		}
		if b, _ := os.ReadFile(path); strings.Contains(string(b), token) {
			t.Errorf("the token is in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

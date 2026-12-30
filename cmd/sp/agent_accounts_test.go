package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Accounts that the admin API stored, as somebody with `sp` finds and uses
// them, with a key of the owner and with one that has limits.
func TestAgentAccountsCommand(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	a, err := app.Start(context.Background(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
		AdminListen: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	t.Setenv("SAFEPIT_URL", a.URL)
	t.Setenv("SAFEPIT_API_KEY", a.APIKey)
	if out, err := agentCLI(t, "", "ls"); err != nil || strings.Contains(out, "ACCOUNT") {
		t.Errorf("without accounts: %q %v", out, err)
	}

	admin, prefix := gateway.NewAdminToken()
	if err := a.Store.CreateAdminToken(t.Context(), store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(admin), Prefix: prefix, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	me, err := a.Store.LookupAPIKey(t.Context(), store.HashKey(a.APIKey))
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(150 * time.Minute)
	for name, req := range map[string]proto.PutAgentAccountRequest{
		"claude/work": {Token: "tok-1", ExpiresAt: &soon}, "claude/home": {Token: "tok-2"}, "copilot/me": {Token: "tok-3"},
	} {
		b, _ := json.Marshal(req)
		r, _ := http.NewRequest("PUT", a.AdminURL+"/admin/v1/owners/"+me.OwnerID+"/agent-accounts/"+name, bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+admin)
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(r)
		if err != nil || resp.StatusCode != 201 {
			t.Fatalf("%s: %v %v", name, resp, err)
		}
		resp.Body.Close()
	}
	out, err := agentCLI(t, "", "ls")
	if err != nil || !strings.Contains(out, "AGENT    ACCOUNT  DEFAULT  EXPIRES\n") || !strings.Contains(out, "in 3h") || strings.Contains(out, "LOGGED IN") || strings.Contains(out, "tok-") {
		t.Errorf("%q %v", out, err)
	}
	var rows []accountRow
	if out, err := agentCLI(t, "", "ls", "--json"); err != nil || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 3 || rows[1].Account != "work" || rows[1].ExpiresAt == nil {
		t.Errorf("%q %v", out, err)
	}

	uses := func(id string) string {
		t.Helper()
		code, out, stderr, err := runExecCLI(t, "", []string{"--shell", `printf %s "$CLAUDE_CODE_OAUTH_TOKEN"; test ! -f ~/.local/share/opencode/auth.json || printf ' copilot'`, id})
		if err != nil || code != 0 {
			t.Fatalf("%d %v %s", code, err, stderr)
		}
		return out
	}
	if got := uses(createCLI(t, "--template=base", "--agent-auth=claude=home,copilot")); got != "sp-proxy-managed copilot" {
		t.Errorf("the sandbox has %q", got)
	}
	for _, bad := range []string{"claude=", "claude,claude=home", "nope=x"} {
		if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--agent-auth=" + bad}) }); err == nil || !strings.Contains(err.Error(), "--agent-auth: ") {
			t.Errorf("%s: %v", bad, err)
		}
	}

	// A key with limits has the accounts that sp key gives it, and no logins.
	made, _, err := key(t, "create", "--owner="+me.OwnerID, "--agent-account=claude=work", "--allow=", "--data-dir="+dir)
	if err != nil {
		t.Fatal(err)
	}
	limited := ""
	for _, w := range strings.Fields(made) {
		if strings.HasPrefix(w, "sp_") {
			limited = w
		}
	}
	if list, _, err := key(t, "ls", "--data-dir="+dir); err != nil || !strings.Contains(list, "agent-account=claude=work") {
		t.Errorf("%q %v", list, err)
	}
	t.Setenv("SAFEPIT_API_KEY", limited)
	if out, err := agentCLI(t, "", "ls"); err != nil || !strings.Contains(out, "work") || strings.Contains(out, "home") {
		t.Errorf("%q %v", out, err)
	}
	if got := uses(createCLI(t, "--template=base", "--agent-auth=claude=work")); got != "sp-proxy-managed" {
		t.Errorf("the sandbox of the limited key has %q", got)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--template=base", "--agent-auth=claude=home"}) }); err == nil {
		t.Error("it may use another account")
	}
}

func TestCreatePreviewAuth(t *testing.T) {
	_, c := agentApp(t)
	for _, want := range []string{"token", "public"} {
		sb, err := c.GetSandbox(t.Context(), createCLI(t, "--template=base", "--preview-auth="+want))
		if err != nil || sb.PreviewAuth != want {
			t.Errorf("%q %v, want %q", sb.PreviewAuth, err, want)
		}
	}
	for _, bad := range []string{"", "private"} {
		if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--preview-auth=" + bad}) }); err == nil || !strings.Contains(err.Error(), "public or token") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

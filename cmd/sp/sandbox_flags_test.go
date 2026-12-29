package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
)

const canary = "canary-value-of-a-secret"

// giveSecret stores a secret in the running a, as sp secret set --provider does.
func giveSecret(t *testing.T, a *app.App, provider string) {
	t.Helper()
	sec, err := gateway.SealSecret("other-cluster", "dev", provider, gateway.SecretProviders[provider], canary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Gateway.ImportSecret(context.Background(), "other-cluster", sec, "dev"); err != nil {
		t.Fatal(err)
	}
}

func varsFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vars")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadVarsFile(t *testing.T) {
	got, err := readVarsFile(varsFile(t, "\ufeffA=1\r\n\n # note\nexport B=\"two words\"\nC='x=y # z'\nD=\nE=a#b\nA=2"))
	want := map[string]string{"A": "2", "B": "two words", "C": "x=y # z", "D": "", "E": "a#b"}
	if err != nil || len(got) != len(want) {
		t.Fatalf("%v, %v", got, err)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	// What the file holds is never repeated, not even as the name of a variable.
	for text, want := range map[string]string{
		"A=1\n" + canary:         "line 2",
		"A=1\n" + canary + "=":   "line 2",
		"KEY=\"" + canary + "\n": "line 1: KEY",
		"KEY=" + canary + "\x00": "line 1: KEY",
	} {
		if _, err := readVarsFile(varsFile(t, text)); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), canary) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
	if _, err := readVarsFile(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a missing file is not an error")
	}
}

func TestCreateWithSecret(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	giveSecret(t, a, "anthropic")
	giveSecret(t, a, "openai")

	id := createCLI(t, "--secret", "anthropic,openai", "--allow", "example.com", "--env-file", varsFile(t, "A=file\nB=file\n"), "-e", "B=flag")
	_, out, _, err := runExecCLI(t, "", []string{id, "--", "sh", "-c", `echo "$ANTHROPIC_API_KEY $CODEX_API_KEY $A $B"`})
	if want := strings.Repeat(gateway.DefaultPlaceholder+" ", 2) + "file flag\n"; err != nil || out != want {
		t.Errorf("the sandbox has %q, want %q (%v)", out, want, err)
	}
	_, c, err := cliConnect("")
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.GetEgress(context.Background(), id)
	if want := []string{"example.com", "api.anthropic.com", "api.openai.com"}; err != nil || !slices.Equal(info.AllowDomains, want) || len(info.Credentials) != 2 {
		t.Errorf("egress %+v, %v; want %v", info, err, want)
	}

	for name, args := range map[string][]string{
		"-e":         {"-e", "ANTHROPIC_API_KEY=" + canary},
		"--env-file": {"--env-file", varsFile(t, "ANTHROPIC_API_KEY="+canary)},
	} {
		_, stderr, err := runCLI(t, "", func() error { return cmdCreate(append(args, "--secret", "anthropic")) })
		if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") || !strings.Contains(err.Error(), "secret anthropic") || strings.Contains(err.Error()+stderr, canary) {
			t.Errorf("%s with the variable of a secret: %v", name, err)
		}
	}
	if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--secret", "nope"}) }); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Errorf("a secret that doesn't exist: %v", err)
	}
}

func TestCreateSize(t *testing.T) {
	setupTestHome(t)
	var got proto.CreateSandboxRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = proto.CreateSandboxRequest{}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"sb1"}`))
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_API_KEY", "k")
	for flag, want := range map[string]int{"512": 512, "512M": 512, "2g": 2048, "2GiB": 2048} {
		if _, _, err := runCLI(t, "", func() error {
			return cmdCreate([]string{"--url", srv.URL, "--vcpus", "2", "--memory", flag, "--disk", "20G"})
		}); err != nil || got.VCPUs != 2 || got.MemoryMiB != want || got.DiskMiB != 20480 || got.Egress != nil {
			t.Errorf("--memory %s: %+v, %v", flag, got, err)
		}
	}
	for _, args := range [][]string{
		{"--vcpus", "0"}, {"--vcpus", "x"}, {"--memory", "64"}, {"--memory", "2T"}, {"--memory", "-1G"}, {"--memory", "99999999999999G"}, {"--disk", "64M"}, {"--disk", "x"}, {"--secret", ""},
	} {
		if _, _, err := runCLI(t, "", func() error { return cmdCreate(append(args, "--url", srv.URL)) }); err == nil || !strings.Contains(err.Error(), args[0][1:]) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// sp run has a store of its own, so it brings the secrets from the user's.
func TestRunWithSecret(t *testing.T) {
	setupTestHome(t)
	dir := secretDir(t)
	if _, _, err := secretCmd(t, canary, "set", "claude", "--provider", "anthropic", "--data-dir", dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", canary) // the sandbox of the local runtime starts from this environment
	run := func(args ...string) (int, string, string, error) {
		code := 0
		out, stderr, err := runCLI(t, "", func() (err error) {
			code, err = cmdRun(append([]string{"--data-dir", dir}, args...))
			return err
		})
		return code, out, stderr, err
	}
	code, out, stderr, err := run("--secret", "claude", "--env-file", varsFile(t, "A=1"), "--vcpus", "2", "--", "sh", "-c", `echo "$ANTHROPIC_API_KEY $A"; exit 3`)
	if err != nil || code != 3 || out != gateway.DefaultPlaceholder+" 1\n" || !strings.Contains(stderr, "--vcpus") {
		t.Errorf("code %d, %q, %q, %v", code, out, stderr, err)
	}
	if _, _, stderr, err := run("--secret", "claude", "--env-file", varsFile(t, "ANTHROPIC_API_KEY="+canary), "--", "true"); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") || strings.Contains(err.Error()+stderr, canary) {
		t.Errorf("the variable of the secret in the file: %v", err)
	}
	if _, _, _, err := run("--secret", "nope", "--", "true"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("a secret that doesn't exist: %v", err)
	}
}

//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// fakeAgents puts scripts on the PATH of the local sandboxes, in place of the
// official clients.
func fakeAgents(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func agentApp(t *testing.T) (*app.App, *client.Client) {
	t.Helper()
	a := startCLIApp(t)
	loginCLI(t, a)
	c, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	return a, c
}

func noSandboxes(t *testing.T, c *client.Client) {
	t.Helper()
	list, err := c.ListSandboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("the login sandbox is still there: %+v", list)
	}
}

func agentCLI(t *testing.T, in string, args ...string) (string, error) {
	t.Helper()
	out, _, err := runCLI(t, in, func() error { return cmdAgent(args) })
	return out, err
}

const fakeCodex = `test "$1 $2" = "login --device-auth" || exit 64
printf 'code: '; read code
umask 077; mkdir -p "$HOME/.codex"
printf '{"session":"%s"}' "$code" > "$HOME/.codex/tmp" && mv "$HOME/.codex/tmp" "$HOME/.codex/auth.json"
echo done
`

// The way of a user: log in once in a terminal, start sandboxes logged in, log
// out.
func TestAgentLoginToLogout(t *testing.T) {
	fakeAgents(t, map[string]string{"codex": fakeCodex})
	_, c := agentApp(t)
	l := startOnTTY(t, nil, "agent", "login", "codex")
	l.waitFor(t, "code: ")
	io.WriteString(l.master, "FAKE-1\r")
	if st := l.wait(t); st.ExitCode() != 0 {
		t.Fatalf("exit %d: %s", st.ExitCode(), l.output())
	}
	l.waitFor(t, "sp create --agent-auth codex")
	if !strings.Contains(l.output(), "under its vendor's terms") {
		t.Errorf("no note about the terms: %s", l.output())
	}
	noSandboxes(t, c)

	id := createCLI(t, "--agent-auth", "codex")
	sb, err := c.GetSandbox(context.Background(), id)
	if err != nil || sb.Template != agentTemplate || len(sb.AgentAuth) != 1 {
		t.Fatalf("%+v, %v", sb, err)
	}
	code, out, stderr, err := runExecCLI(t, "", []string{"--shell", "cat ~/.codex/auth.json", id})
	if err != nil || code != 0 || out != `{"session":"FAKE-1"}` {
		t.Fatalf("the session in the sandbox: %q %q, %d, %v", out, stderr, code, err)
	}
	if out, err := agentCLI(t, "", "ls"); err != nil || !strings.Contains(out, "codex") || !strings.Contains(out, id) || strings.Contains(out, "FAKE") {
		t.Errorf("ls: %q, %v", out, err)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--agent-auth", "codex"}) }); err == nil || !strings.Contains(err.Error(), "in use in another sandbox") {
		t.Errorf("a second sandbox: %v", err)
	}
	if _, err := agentCLI(t, "", "logout", "codex"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("logout while in use: %v", err)
	}
	if out, err := agentCLI(t, "", "logout", "codex", "--force"); err != nil || out != "logged out of codex\n" {
		t.Errorf("logout: %q, %v", out, err)
	}
	if code, out, _, _ := runExecCLI(t, "", []string{"--shell", "cat ~/.codex/auth.json", id}); code == 0 {
		t.Errorf("after the logout the sandbox still has %q", out)
	}
	if out, err := agentCLI(t, "", "ls", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("ls after the logout: %q, %v", out, err)
	}
}

// A login that isn't one leaves no sandbox and no profile.
func TestAgentLoginFails(t *testing.T) {
	fakeAgents(t, map[string]string{
		"claude": "exit 7\n",
		"agy":    "echo bye\n",
		"codex":  "echo waiting; sleep 60\n",
	})
	_, c := agentApp(t)
	for _, tc := range []struct{ agent, want string }{
		{"claude", "ended with exit code 7; nothing was saved"},
		{"agy", "not logged in there yet"},
		{"codex", "the login was stopped"},
	} {
		l := startOnTTY(t, nil, "agent", "login", tc.agent)
		if tc.agent == "codex" {
			l.waitFor(t, "waiting")
			l.cmd.Process.Signal(os.Interrupt)
		}
		if st := l.wait(t); st.ExitCode() == 0 {
			t.Errorf("%s: exit 0", tc.agent)
		}
		l.waitFor(t, tc.want)
		noSandboxes(t, c)
	}
	if list, err := c.ListAuthProfiles(context.Background()); err != nil || len(list) != 0 {
		t.Errorf("profiles: %+v, %v", list, err)
	}
}

func TestAgentSetupToken(t *testing.T) {
	_, c := agentApp(t)
	out, err := agentCLI(t, "FAKE-SETUP\n", "login", "claude", "--setup-token")
	if err != nil || strings.Contains(out, "FAKE") {
		t.Fatalf("%q, %v", out, err)
	}
	noSandboxes(t, c)
	id := createCLI(t, "--agent-auth", "claude", "--template", "base")
	code, out, _, err := runExecCLI(t, "", []string{"--shell", "printf %s \"$CLAUDE_CODE_OAUTH_TOKEN\"", id})
	if err != nil || code != 0 || out != "FAKE-SETUP" {
		t.Errorf("in the sandbox: %q, %d, %v", out, code, err)
	}
	if sb, err := c.GetSandbox(context.Background(), id); err != nil || sb.Template != "base" {
		t.Errorf("--template was not kept: %+v, %v", sb, err)
	}
}

func TestAgentUsage(t *testing.T) {
	setupTestHome(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "usage: sp agent"},
		{[]string{"nope"}, "unknown agent command"},
		{[]string{"login"}, "usage: sp agent login"},
		{[]string{"login", "nope"}, "there are: agy, claude, codex, opencode"},
		{[]string{"login", "codex", "--setup-token"}, "only for claude"},
		{[]string{"login", "claude", "--port-forward"}, "only for codex"},
		{[]string{"logout"}, "usage: sp agent logout"},
		{[]string{"ls", "x"}, "usage: sp agent ls"},
	} {
		if _, err := agentCLI(t, "", tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	if _, err := agentCLI(t, "", "login", "-h"); err != nil {
		t.Errorf("-h: %v", err)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--agent-auth", "claude,nope"}) }); err == nil || !strings.Contains(err.Error(), `unknown agent "nope"`) {
		t.Errorf("create: %v", err)
	}
}

// The browser's return reaches the codex in the sandbox, with its answer, and
// nothing else gets through.
func TestCodexCallback(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	// What the handler asks the sandbox to run, run here against a fake codex.
	codex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/callback" {
			http.Redirect(w, r, "http://localhost:1455/success?q="+r.URL.Query().Get("code"), http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<p>signed in</p>")
	}))
	defer codex.Close()
	var ran []proto.ExecRequest
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req proto.ExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		ran = append(ran, req)
		cmd := exec.Command(req.Cmd[0], req.Cmd[1:]...)
		cmd.Stdin = strings.NewReader(strings.Replace(req.Stdin, "http://"+codexCallback, codex.URL, 1))
		out, err := cmd.Output()
		if err != nil {
			t.Error(err)
		}
		json.NewEncoder(w).Encode(proto.ExecResult{Stdout: string(out)})
	}))
	defer gw.Close()
	c, err := cliNewClient(gw.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	h := callbackHandler(c, "sb1")
	get := func(method, host, target string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+target, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := get("GET", "localhost:1455", "/auth/callback?code=FAKE&state=a%22b")
	if w.Code != http.StatusFound || w.Header().Get("Location") != "http://localhost:1455/success?q=FAKE" {
		t.Fatalf("%d %v %q", w.Code, w.Header(), w.Body)
	}
	if args := fmt.Sprint(ran[0].Cmd); strings.Contains(args, "FAKE") {
		t.Errorf("the code of the login is in the arguments: %s", args)
	}
	if w := get("GET", "localhost:1455", "/success?q=1"); w.Code != 200 || w.Body.String() != "<p>signed in</p>" {
		t.Errorf("%d %q", w.Code, w.Body)
	}
	n := len(ran)
	for _, bad := range [][3]string{
		{"GET", "evil.test:1455", "/auth/callback?code=x"},
		{"POST", "localhost:1455", "/auth/callback?code=x"},
		{"GET", "localhost:1455", "/cancel"},
		{"GET", "localhost:1455", `/success?q="`},
	} {
		if w := get(bad[0], bad[1], bad[2]); w.Code < 400 {
			t.Errorf("%v: %d", bad, w.Code)
		}
	}
	if len(ran) != n {
		t.Errorf("%d requests got through", len(ran)-n)
	}
}

// Whatever is tried during a login, the browser's port is given back.
func TestCodexPortForward(t *testing.T) {
	fakeAgents(t, map[string]string{"codex": `test "$*" = login || exit 64
mkdir -p "$HOME/.codex"; echo '{"session":"FAKE"}' > "$HOME/.codex/auth.json"; echo open the page; read x
`})
	_, c := agentApp(t)
	l := startOnTTY(t, nil, "agent", "login", "codex", "--port-forward")
	l.waitFor(t, "open the page")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + codexCallback + "/other")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status %d", resp.StatusCode)
	}
	io.WriteString(l.master, "\r")
	if st := l.wait(t); st.ExitCode() != 0 {
		t.Fatalf("exit %d: %s", st.ExitCode(), l.output())
	}
	if list, err := c.ListAuthProfiles(context.Background()); err != nil || len(list) != 1 {
		t.Errorf("profiles: %+v, %v", list, err)
	}
	noSandboxes(t, c)
}

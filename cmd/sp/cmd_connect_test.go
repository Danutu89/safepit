//go:build linux || darwin

package main

import (
	"encoding/json"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
)

// TestFakeSSHTunnel is no test: the fake ssh runs it for -W.
func TestFakeSSHTunnel(t *testing.T) {
	addr := os.Getenv("FAKE_SSH_W")
	if addr == "" {
		t.Skip("only for the fake ssh")
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		os.Stderr.WriteString("channel 0: open failed: connect failed: Connection refused\n")
		os.Exit(255)
	}
	go func() {
		io.Copy(c, os.Stdin)
		c.(*net.TCPConn).CloseWrite()
	}()
	io.Copy(os.Stdout, c)
	os.Exit(0)
}

type fakeServer struct{ etc, log string }

func (f fakeServer) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// fakeSSH puts an ssh, id and sudo on PATH. Remote commands run here, with
// f.etc in place of /etc/safepit. FAKE_USER=root is a login as root;
// FAKE_SUDO_PASSWORD is what sudo wants; FAKE_SSH_FAIL makes ssh fail.
func fakeSSH(t *testing.T, listen, publicURL, key string) fakeServer {
	t.Helper()
	f := fakeServer{etc: filepath.Join(t.TempDir(), "etc"), log: filepath.Join(t.TempDir(), "log")}
	if err := os.MkdirAll(f.etc, 0o700); err != nil {
		t.Fatal(err)
	}
	env := "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_LISTEN=" + listen + "\nSAFEPIT_PUBLIC_URL=" + publicURL + "\nSAFEPIT_DOMAIN=localhost\n"
	for name, text := range map[string]string{"server.env": env, "api-key": key + "\n"} {
		if err := os.WriteFile(filepath.Join(f.etc, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fakeAgents(t, map[string]string{
		"ssh": `printf '%s ' ssh "$@" >> "$FAKE_LOG"; echo >> "$FAKE_LOG"
[ -z "$FAKE_SSH_FAIL" ] || { echo "$FAKE_SSH_FAIL" >&2; exit 255; }
w=
while [ $# -gt 0 ]; do
  case "$1" in
    -W) w=$2; shift ;;
    -o) shift ;;
    --) shift; break ;;
  esac
  shift
done
[ -z "$w" ] || FAKE_SSH_W=$w exec "$FAKE_TEST_BIN" -test.run '^TestFakeSSHTunnel$'
shift
echo "Welcome to the server, key=none"
exec sh -c "$(printf '%s' "$*" | sed "s#/etc/safepit#$FAKE_ETC#g")"
`,
		"id": `if [ "$FAKE_USER" = root ]; then echo 0; else echo 1000; fi`,
		"sudo": `case "$1" in
  -n) shift; [ -z "$FAKE_SUDO_PASSWORD" ] || { echo "sudo: a password is required" >&2; exit 1; } ;;
  -S) shift; read -r got; [ "$got" = "$FAKE_SUDO_PASSWORD" ] || { echo "Sorry, try again." >&2; exit 1; } ;;
esac
exec "$@"
`,
	})
	t.Setenv("FAKE_LOG", f.log)
	t.Setenv("FAKE_ETC", f.etc)
	t.Setenv("FAKE_TEST_BIN", os.Args[0])
	for _, name := range []string{"FAKE_USER", "FAKE_SUDO_PASSWORD", "FAKE_SSH_FAIL", "FAKE_SSH_W"} {
		t.Setenv(name, "")
	}
	return f
}

func connectCLI(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLI(t, "", func() error { return cmdConnect(args) })
}

func TestConnectThroughSSH(t *testing.T) {
	a := startCLIApp(t)
	fakeSelf(t)
	u, err := url.Parse(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	f := fakeSSH(t, "127.0.0.1:"+u.Port(), "http://localhost:"+u.Port(), a.APIKey)
	out, stderr, err := connectCLI(t, "me@vps")
	if err != nil {
		t.Fatalf("connect: %v (stderr %q)", err, stderr)
	}
	if !strings.Contains(out, "through SSH") || !strings.Contains(out, "sp code") {
		t.Errorf("stdout: %q", out)
	}
	if strings.Contains(out+stderr+f.calls(t), a.APIKey) {
		t.Error("the API key is in the output or in the arguments of ssh")
	}
	cfg, path, err := cliLoadConfig()
	want := cliConfig{URL: "http://localhost:" + u.Port(), APIKey: a.APIKey, SSH: "me@vps"}
	if err != nil || cfg != want {
		t.Fatalf("saved %+v, want %+v (%v)", cfg, want, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("config: %v %v", st, err)
	}
	if !sshConfigured() {
		t.Error("~/.ssh/config has no block")
	}

	// Commands go through ssh, streams and uploads too.
	before := strings.Count(f.calls(t), "-W localhost:"+u.Port())
	id := createCLI(t)
	if n := strings.Count(f.calls(t), "-W localhost:"+u.Port()); n <= before {
		t.Errorf("create did not go through ssh:\n%s", f.calls(t))
	}
	big := strings.Repeat("x", 300_000)
	code, got, stderr, err := runExecCLI(t, big, []string{"-i", id, "--", "cat"})
	if err != nil || code != 0 || got != big {
		t.Errorf("exec: code %d, %d bytes, %v %q", code, len(got), err, stderr)
	}

	// A URL and a key that are both given are another server's.
	t.Setenv("SAFEPIT_URL", a.URL)
	t.Setenv("SAFEPIT_API_KEY", a.APIKey)
	before = strings.Count(f.calls(t), "\n")
	createCLI(t)
	if strings.Count(f.calls(t), "\n") != before {
		t.Error("a server given in the environment was reached through ssh")
	}
	t.Setenv("SAFEPIT_URL", "")
	t.Setenv("SAFEPIT_API_KEY", "")

	// login keeps the way to the saved server, and drops it for another URL.
	if _, stderr, err := runCLI(t, a.APIKey+"\n", func() error { return cmdLogin(nil) }); err != nil {
		t.Fatalf("login: %v %q", err, stderr)
	}
	if cfg, _, _ := cliLoadConfig(); cfg != want {
		t.Errorf("after login: %+v", cfg)
	}
	loginCLI(t, a)
	if cfg, _, _ := cliLoadConfig(); cfg.SSH != "" {
		t.Errorf("after login --url: %+v", cfg)
	}
}

func TestConnectErrors(t *testing.T) {
	a := startCLIApp(t)
	fakeSelf(t)
	u, _ := url.Parse(a.URL)
	f := fakeSSH(t, "127.0.0.1:"+u.Port(), "http://localhost:"+u.Port(), a.APIKey)
	fails := func(want string, args ...string) {
		t.Helper()
		_, stderr, err := connectCLI(t, args...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("connect %v: %v (stderr %q), want %q", args, err, stderr, want)
		}
		if cfg, _, _ := cliLoadConfig(); cfg != (cliConfig{}) {
			t.Errorf("connect %v saved %+v", args, cfg)
		}
	}
	fails("usage")
	for _, bad := range []string{"-oProxyCommand=x", "a b", "a\nb"} {
		fails("", bad)
	}
	fails("not an SSH destination", "--", "-oProxyCommand=x")
	if f.calls(t) != "" {
		t.Errorf("ssh was run: %s", f.calls(t))
	}
	t.Setenv("FAKE_SSH_FAIL", "Permission denied (publickey).")
	fails("ssh me@vps doesn't work", "me@vps")
	t.Setenv("FAKE_SSH_FAIL", "")
	t.Setenv("FAKE_SUDO_PASSWORD", "hunter2")
	fails("no terminal to ask", "me@vps")
	old := askSudoPassword
	t.Cleanup(func() { askSudoPassword = old })
	askSudoPassword = func(string) (string, error) { return "wrong", nil }
	fails("reading the API key on me@vps failed", "me@vps")
	if err := os.Rename(filepath.Join(f.etc, "api-key"), filepath.Join(f.etc, "x")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_USER", "root")
	fails("no server installed by selfhost.sh", "root@vps")
	if err := os.WriteFile(filepath.Join(f.etc, "api-key"), []byte("sp_revoked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fails("401", "root@vps")

	// The right password, which is nowhere but on stdin.
	t.Setenv("FAKE_USER", "")
	if err := os.Rename(filepath.Join(f.etc, "x"), filepath.Join(f.etc, "api-key")); err != nil {
		t.Fatal(err)
	}
	askSudoPassword = func(string) (string, error) { return "hunter2", nil }
	out, stderr, err := connectCLI(t, "me@vps")
	if err != nil {
		t.Fatalf("connect: %v (stderr %q)", err, stderr)
	}
	if strings.Contains(out+stderr+f.calls(t), "hunter2") {
		t.Error("the sudo password is in the output or in the arguments of ssh")
	}

	// What ssh says is the error of a later command.
	t.Setenv("FAKE_SSH_FAIL", "ssh: connect to host vps port 22: Operation timed out")
	for range 20 { // the write or the read may see it first
		_, _, err = runCLI(t, "", func() error { return cmdLs(nil) })
		if err == nil || !strings.Contains(err.Error(), "through ssh me@vps: ssh: connect to host vps") {
			t.Fatalf("ls without a connection: %v", err)
		}
	}
	t.Setenv("FAKE_SSH_FAIL", "")
	a.Close()
	if _, _, err = runCLI(t, "", func() error { return cmdLs(nil) }); err == nil || !strings.Contains(err.Error(), "Connection refused") {
		t.Fatalf("ls without a server: %v", err)
	}
}

func TestDirectURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://safepit.example.com":     true,
		"http://box.tail1.ts.net:8080":    true,
		"http://100.64.0.7:8080":          true,
		"http://100.128.0.7:8080":         false,
		"http://localhost:8080":           false,
		"http://203.0.113.4:8080":         false,
		"http://box.ts.net.evil.example/": false,
		"":                                false,
		"http://%zz":                      false,
	} {
		if got := directURL(raw); got != want {
			t.Errorf("directURL(%q) = %v", raw, got)
		}
	}
}

// The tailnet's address doesn't answer here, so the way is SSH.
func TestConnectFallsBackToSSH(t *testing.T) {
	a := startCLIApp(t)
	fakeSelf(t)
	u, _ := url.Parse(a.URL)
	fakeSSH(t, ":"+u.Port(), "https://localhost:1", a.APIKey)
	_, stderr, err := connectCLI(t, "me@vps")
	if err != nil {
		t.Fatalf("connect: %v (stderr %q)", err, stderr)
	}
	if !strings.Contains(stderr, "using SSH instead") {
		t.Errorf("stderr: %q", stderr)
	}
	if cfg, _, _ := cliLoadConfig(); cfg.SSH != "me@vps" || cfg.URL != "http://localhost:"+u.Port() {
		t.Errorf("saved %+v", cfg)
	}
}

func TestCode(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	fakeSelf(t)
	code := func(args ...string) (string, string, error) {
		t.Helper()
		return runCLI(t, "", func() error { return cmdCode(args) })
	}
	out, stderr, err := code()
	if err != nil {
		t.Fatalf("code: %v %q", err, stderr)
	}
	id := strings.TrimSpace(out)
	if out != id+"\n" || !strings.HasPrefix(id, "sb") {
		t.Fatalf("stdout has more than the id: %q", out)
	}
	for _, want := range []string{"ssh " + id + ".safepit", "T3 Code", id + ".safepit, user dev", "sp rm " + id, "sp ssh-config --install"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr has no %q:\n%s", want, stderr)
		}
	}
	_, c, err := cliConnect("")
	if err != nil {
		t.Fatal(err)
	}
	hosts := func(id string) []string {
		t.Helper()
		info, err := c.GetEgress(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return info.AllowDomains
	}
	preset, _ := egress.Preset("coding-agent")
	if got := hosts(id); !slices.Equal(got, preset) {
		t.Errorf("hosts: %v, want %v", got, preset)
	}
	for _, h := range []string{"release-assets.githubusercontent.com", "github.com", "claude.ai", "auth.openai.com"} {
		if !slices.Contains(preset, h) {
			t.Errorf("the preset has no %s", h)
		}
	}
	// What sp create gives is as before.
	if coding, _ := egress.Preset("coding"); slices.Contains(coding, "release-assets.githubusercontent.com") {
		t.Error("the preset coding got wider")
	}

	out, _, err = code("--json", "--allow", "example.com", "--timeout", "1h")
	var sb proto.Sandbox
	if err != nil || json.Unmarshal([]byte(out), &sb) != nil {
		t.Fatalf("code --json: %v %q", err, out)
	}
	if sb.Template != agentTemplate {
		t.Errorf("template %q", sb.Template)
	}
	if got := hosts(sb.ID); !slices.Contains(got, "example.com") || len(got) != len(preset)+1 {
		t.Errorf("hosts with --allow: %v", got)
	}

	// With SSH set up here, a sandbox without an SSH server is an error that
	// names the sandbox.
	sshConfigCLI(t, "--install")
	out, _, err = code()
	if id = strings.TrimSpace(out); err == nil || id == "" || !strings.Contains(err.Error(), "the sandbox "+id+" was created") {
		t.Errorf("code without dev-ssh: %q %v", out, err)
	}
	if _, _, err := code("--template", "nope"); err == nil || !strings.Contains(err.Error(), "--coding-agent") {
		t.Errorf("without the template: %v", err)
	}
	if _, _, err := code("x"); err == nil || !strings.HasPrefix(err.Error(), "usage: sp code") {
		t.Errorf("an argument: %v", err)
	}
	if _, help, err := code("-h"); err != nil || !strings.Contains(help, codeUsage) {
		t.Errorf("help: %q %v", help, err)
	}
}

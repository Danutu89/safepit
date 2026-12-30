package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// sp runs a command that talks to a gateway, in this process.
func sp(t *testing.T, in string, args ...string) (code int, stdout, stderr string, err error) {
	t.Helper()
	codes := map[string]func([]string) (int, error){"exec": cmdExec, "jobs": cmdJobs, "shell": cmdShell, "run": cmdRun}
	plain := map[string]func([]string) error{
		"access": cmdAccess, "agent": cmdAgent, "cp": cmdCp, "create": cmdCreate, "desktop": cmdDesktop, "firewall": cmdFirewall, "fork": cmdFork,
		"history": cmdHistory, "login": cmdLogin, "ls": cmdLs, "mcp": cmdMCP, "output": cmdOutput, "pause": cmdPause, "preview": cmdPreview, "rebuild": cmdRebuild,
		"resize": cmdResize, "restore": cmdRestore, "resume": cmdResume, "rm": cmdRm, "snapshot": cmdSnapshot, "ssh-config": cmdSSHConfig,
		"status": cmdStatus, "templates": cmdTemplates, "tunnel": cmdTunnel, "volume": cmdVolume, "webhook": cmdWebhook, "whoami": cmdWhoami,
	}
	stdout, stderr, err = runCLI(t, in, func() (err error) {
		if f := codes[args[0]]; f != nil {
			code, err = f(args[1:])
			return err
		}
		if f := plain[args[0]]; f != nil {
			return f(args[1:])
		}
		return fmt.Errorf("no command %s here", args[0])
	})
	return code, stdout, stderr, err
}

// useServer points the commands of the test at a server with these answers.
func useServer(t *testing.T, have map[string]string) *answers {
	t.Helper()
	setupTestHome(t)
	a, env := answering(t, have)
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	return a
}

// clientCommands is each command that asks the gateway, as it is used.
func clientCommands(t *testing.T) map[string][]string {
	f := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string][]string{
		"access ls": {"access", "ls"}, "access approve": {"access", "approve", "-y", "ar1"}, "access deny": {"access", "deny", "ar1"},
		"agent ls": {"agent", "ls"}, "agent logout": {"agent", "logout", "claude"}, "agent login": {"agent", "login", "claude", "--setup-token"},
		"cp to": {"cp", f, "sb1:/f"}, "cp from": {"cp", "sb1:/f", f + ".new"}, "cp to stdout": {"cp", "sb1:/f", "-"}, "create": {"create"},
		"desktop": {"desktop", "sb1"}, "desktop stop": {"desktop", "--stop", "sb1"}, "desktop revoke": {"desktop", "--revoke", "sb1"},
		"desktop screenshot": {"desktop", "screenshot", "sb1"}, "exec": {"exec", "sb1", "true"},
		"firewall get": {"firewall", "get", "sb1"}, "firewall set": {"firewall", "set", "--allow=a.test", "sb1"}, "fork": {"fork", "sb1"},
		"history": {"history", "sb1"}, "output": {"output", "sb1", "ex1"}, "jobs ls": {"jobs", "ls", "sb1"}, "jobs logs": {"jobs", "logs", "sb1", "4"},
		"jobs kill": {"jobs", "kill", "sb1", "4"}, "jobs wait": {"jobs", "wait", "sb1"}, "ls": {"ls"}, "pause": {"pause", "sb1"}, "resume": {"resume", "sb1"},
		"preview": {"preview", "sb1", "80"}, "rebuild": {"rebuild", "-y", "sb1"}, "resize": {"resize", "sb1", "--vcpus=2"},
		"restore": {"restore", "sb1", "--snapshot=s", "-y"}, "rm": {"rm", "sb1"}, "snapshot save": {"snapshot", "save", "sb1", "--name=s"},
		"snapshot ls": {"snapshot", "ls"}, "snapshot rm": {"snapshot", "rm", "s"}, "snapshot files": {"snapshot", "files", "s"},
		"snapshot import": {"snapshot", "import", "alpine", "--name=s"}, "status": {"status", "sb1"}, "templates": {"templates"}, "tunnel": {"tunnel", "sb1", "80"},
		"volume create": {"volume", "create", "v", "--size=1G"}, "volume ls": {"volume", "ls"}, "volume resize": {"volume", "resize", "v", "--size=2G"}, "volume rm": {"volume", "rm", "v"},
		"webhook create": {"webhook", "create", "https://a.test"}, "webhook ls": {"webhook", "ls"}, "webhook set": {"webhook", "set", "--disable", "wh1"},
		"webhook rotate": {"webhook", "rotate", "wh1"}, "webhook test": {"webhook", "test", "wh1"}, "webhook rm": {"webhook", "rm", "wh1"},
		"webhook deliveries": {"webhook", "deliveries", "wh1"}, "webhook retry": {"webhook", "retry", "wh1", "wd1"}, "whoami": {"whoami"},
	}
}

// Without a key every command says how to get one, and prints nothing that a
// script would take for a result.
func TestCommandsWithoutAKey(t *testing.T) {
	setupTestHome(t)
	for name, args := range clientCommands(t) {
		if code, out, _, err := sp(t, "x\n", args...); err == nil || !strings.Contains(err.Error(), "no API key set") || out != "" {
			t.Errorf("%s: exit %d, %q, %v", name, code, out, err)
		}
	}
}

// Nor does a refusal of the server look like a result, and what it says gets to
// the user: escaped, and without the key.
func TestCommandsRefusedByTheServer(t *testing.T) {
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not for you \x1b[31m " + testKey})
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", testKey)
	for name, args := range clientCommands(t) {
		_, out, errOut, err := sp(t, "x\n", args...)
		if err == nil || out != "" {
			t.Errorf("%s: %q, %v", name, out, err)
			continue
		}
		// sp rm says it for each sandbox, on stderr.
		if all := errOut + err.Error(); !strings.Contains(all, "not for you") || strings.Contains(all, testKey) || strings.Contains(all, "\x1b") {
			t.Errorf("%s: the message does not say why, or has the key or an escape: %q", name, all)
		}
	}
}

// With --json the error is in the result too, for who reads only that.
func TestExecJSONWithoutAKey(t *testing.T) {
	setupTestHome(t)
	code, out, _, err := sp(t, "", "exec", "--json", "sb1", "true")
	var res struct {
		ExitCode int `json:"exit_code"`
		Error    string
	}
	if json.Unmarshal([]byte(out), &res) != nil || err == nil || code != exitTrouble || res.ExitCode != exitTrouble || !strings.Contains(res.Error, "no API key set") {
		t.Errorf("exit %d, %v:\n%s", code, err, out)
	}
}

// A command that is written wrong asks the server nothing.
func TestCommandsUsedWrong(t *testing.T) {
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("asked for %s %s", r.Method, r.URL) }))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", testKey)
	for _, tc := range []struct {
		args string
		want string
	}{
		{"access", "usage: sp access"}, {"access grant", "grant"}, {"access ls x", "usage: sp access"}, {"access approve", "usage: sp access"},
		{"access ls --nope", "--nope"},
		{"agent logout claude x", `unexpected argument "x"`},
		{"cp a b", "exactly one side"}, {"cp sb1:/a sb2:/b", "exactly one side"}, {"cp sb1:/a", "usage: sp cp"}, {"cp sb1: a", "remote path is empty"}, {"cp a sb1:", "remote path is empty"},
		{"create --timeout=-1s", "must not be negative"}, {"create --upload", "goes with --devcontainer"},
		{"desktop", "usage: sp desktop"}, {"desktop --stop --stream sb1", "use one of"}, {"desktop --ttl=5m sb1", "made with --stream"}, {"desktop --stream --ttl=1s sb1", "from 1m to 24h"},
		{"desktop screenshot", "usage: sp desktop screenshot"}, {"desktop screenshot sb1 x", `unexpected argument "x"`},
		{"exec --timeout=-1s sb1 true", "must not be negative"},
		{"fork", "usage: sp fork"}, {"fork sb1 --count=0", "--count must be from 1"}, {"fork sb1 --metadata=x", "want KEY=VALUE"},
		{"login x", "usage: sp login"},
		{"mcp", "usage: sp mcp"}, {"mcp add", `unknown command "add"`},
		{"rebuild", "usage: sp rebuild"}, {"restore sb1", "--snapshot is required"}, {"restore", "usage: sp restore"},
		{"rm", "usage: sp rm"},
		{"shell", "usage: sp shell"},
		{"snapshot", "usage: sp snapshot"}, {"snapshot make", `unknown snapshot command "make"`}, {"snapshot save sb1", "--name is required"}, {"snapshot save", "usage: sp snapshot save"},
		{"snapshot ls x", "usage: sp snapshot ls"}, {"snapshot ls -q --json", "choose one of"}, {"snapshot rm", "usage: sp snapshot rm"},
		{"snapshot files", "usage: sp snapshot files"}, {"snapshot files a b c", "usage: sp snapshot files"}, {"snapshot import alpine", "--name is required"}, {"snapshot import", "usage: sp snapshot import"},
		{"status", "usage: sp status"}, {"templates x", `unexpected argument "x"`},
		{"volume", "usage: sp volume"}, {"volume make", `unknown volume command "make"`}, {"volume create", "usage: sp volume create"}, {"volume create v", "--size is required"},
		{"volume create v --size=1", "want MiB"}, {"volume resize v", "--size is required"}, {"volume ls x", "usage: sp volume ls"}, {"volume ls -q --json", "choose one of"}, {"volume rm", "usage: sp volume rm"},
		{"create --volume=v", "want NAME:/PATH"}, {"create --volume=:/data", "want NAME:/PATH"}, {"create --volume=v:data", "absolute path"}, {"create --volume=v:/etc/x", "belongs to the system"},
		{"create --volume=a:/a --volume=b:/b", "a sandbox can have 1"},
		{"tunnel sb1", "usage: sp tunnel"}, {"tunnel sb1 0", "port"},
		{"webhook", "usage: sp webhook"}, {"webhook rm", "usage: sp webhook"}, {"webhook set wh1", "nothing to change"}, {"webhook set --enable --disable wh1", "exclude each other"},
		{"whoami x", `unexpected argument "x"`},
	} {
		if _, out, _, err := sp(t, "", strings.Fields(tc.args)...); err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Errorf("sp %s: %q, %v, want %q", tc.args, out, err, tc.want)
		}
	}
}

// -h explains on stderr, is no error, and needs no server.
func TestCommandsHelp(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_URL", "http://127.0.0.1:1")
	for _, name := range []string{
		"access", "access ls", "agent", "agent ls", "agent login", "agent logout", "cp", "create", "desktop", "desktop screenshot", "exec", "firewall get", "firewall set",
		"fork", "history", "jobs ls", "login", "ls", "mcp install", "output", "pause", "preview", "rebuild", "resize", "restore", "resume", "rm", "shell",
		"snapshot", "snapshot save", "snapshot ls", "snapshot rm", "snapshot files", "snapshot import", "ssh-config", "status", "templates", "tunnel", "volume", "volume create", "volume ls", "volume resize", "volume rm", "webhook", "webhook ls", "whoami",
	} {
		code, out, usage, err := sp(t, "", append(strings.Fields(name), "-h")...)
		if code != 0 || err != nil || out != "" || !strings.Contains(usage, "usage: sp "+strings.Fields(name)[0]) {
			t.Errorf("sp %s -h: exit %d, %v, %q %q", name, code, err, out, usage)
		}
	}
}

// Errors of the server and of the way to it, as the user reads them.
func TestDescribeError(t *testing.T) {
	const base = "http://gw.test"
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"none":            {nil, ""},
		"rate limit":      {&client.APIError{StatusCode: 429, Message: "slow down", RetryAfter: 7 * time.Second}, "rate limited (HTTP 429): slow down (retry after 7s)"},
		"a big file":      {&client.APIError{StatusCode: 413}, "64 MiB"},
		"no words":        {&client.APIError{StatusCode: 500}, "server error (HTTP 500)"},
		"not there":       {&client.APIError{StatusCode: 404, Message: "sandbox not found"}, "sandbox not found; sp ls lists yours"},
		"gone":            {&client.APIError{StatusCode: 410, Message: "it was lost"}, "it was lost; start another with sp create"},
		"a local file":    {&client.TooLargeError{What: "file", Size: 5}, "per-file limit is 64 MiB"},
		"a long command":  {&client.TooLargeError{What: "exec request", Size: 5}, "exec request is too large: 5 bytes"},
		"something else":  {errors.New("plain"), "plain"},
		"escapes in text": {errors.New("a\x1b[31mb"), `a\x1b[31mb`},
	} {
		got := cliError(base, tc.err)
		if tc.err == nil {
			if got != nil {
				t.Errorf("%s: %v", name, got)
			}
			continue
		}
		if got == nil || !strings.Contains(got.Error(), tc.want) || strings.Contains(got.Error(), "\x1b") {
			t.Errorf("%s: %v, want %q", name, got, tc.want)
		}
	}
	// A server that takes the request and does not answer.
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL, APIKey: testKey, HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ListSandboxes(t.Context())
	if got := cliError(srv.URL, err); got == nil || got.Error() != "cannot reach server at "+srv.URL+": timed out" {
		t.Errorf("a timeout: %v", got)
	}
}

// Nobody listens at the default address, most likely because no server was
// ever set: say how. With one set, that is not what is wrong.
func TestUnreachableServerHint(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_API_KEY", testKey)
	if h := noServerHint("http://localhost:8080"); !strings.Contains(h, "no server is set") {
		t.Errorf("no server: %q", h)
	}
	if _, err := cliSaveConfig(cliConfig{URL: "http://localhost:8080", APIKey: testKey}); err != nil {
		t.Fatal(err)
	}
	if h := noServerHint("http://localhost:8080"); h != "" {
		t.Errorf("a server that was saved: %q", h)
	}
	if _, _, _, err := sp(t, "", "ls", "--url=http://127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "cannot reach server at http://127.0.0.1:1") {
		t.Errorf("ls: %v", err)
	}
}

func TestSaveConfigFails(t *testing.T) {
	setupTestHome(t)
	path, err := cliConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0o700); err != nil {
		t.Fatal(err)
	}
	// Something else has the name of the directory.
	if err := os.WriteFile(filepath.Dir(path), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cliSaveConfig(cliConfig{URL: "http://a.test"}); err == nil || !strings.Contains(err.Error(), "create config dir") {
		t.Errorf("a file in the way of the directory: %v", err)
	}
	// And that of the file: the key must not be left beside it.
	if err := errors.Join(os.Remove(filepath.Dir(path)), os.MkdirAll(filepath.Join(path, "x"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if _, err := cliSaveConfig(cliConfig{URL: "http://a.test", APIKey: testKey}); err == nil {
		t.Error("replaced a directory")
	}
	if l, err := os.ReadDir(filepath.Dir(path)); err != nil || len(l) != 1 {
		t.Errorf("left beside the config: %v, %v", l, err)
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	for _, args := range [][]string{{"ls"}, {"whoami"}} {
		if _, _, _, err := sp(t, "", args...); err == nil || !strings.Contains(err.Error(), "config dir") {
			t.Errorf("%q without a home: %v", args, err)
		}
	}
}

func TestAccessOutput(t *testing.T) {
	a := useServer(t, map[string]string{"GET /v1/access-requests": "200 []"})
	if _, out, errOut, err := sp(t, "", "access", "ls"); err != nil || out != "" || errOut != "No access requests are waiting.\n" {
		t.Errorf("none waiting: %q %q %v", out, errOut, err)
	}
	if _, _, errOut, err := sp(t, "", "access", "ls", "--all"); err != nil || errOut != "No access requests.\n" {
		t.Errorf("none at all: %q %v", errOut, err)
	}
	a.set("GET /v1/access-requests", `200 [{"id":"ar1","sandbox_id":"sb1","state":"pending","hosts":["a.test","b.test"],"reason":"`+strings.Repeat("é", 80)+`","created_at":"2026-01-01T00:00:00Z"}]`)
	_, out, _, err := sp(t, "", "access", "ls")
	if r := rows(out); err != nil || len(r) != 1 || r[0][0] != "ar1" || r[0][4] != "a.test,b.test" || r[0][5] != strings.Repeat("é", maxReasonCell-1)+"…" {
		t.Errorf("a long reason: %q, %v", out, err)
	}
	a.set("GET /v1/access-requests", "404 404 page not found")
	if _, _, _, err := sp(t, "", "access", "ls"); err == nil || !strings.Contains(err.Error(), "older than sp access") {
		t.Errorf("an old server: %v", err)
	}
}

func (a *answers) set(key, answer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.have[key] = answer
}

func TestAgentLogoutOutput(t *testing.T) {
	a := useServer(t, map[string]string{"DELETE /v1/auth-profiles/codex": `200 {"failed":["sb1","sb2"]}`})
	// The login is gone, and still it is an error: two sandboxes may have it.
	_, out, _, err := sp(t, "", "agent", "logout", "codex")
	if out != "logged out of codex\n" || err == nil || !strings.Contains(err.Error(), "sp rm sb1 sb2") {
		t.Errorf("%q, %v", out, err)
	}
	a.set("DELETE /v1/auth-profiles/codex", "200 {}")
	if _, _, _, err := sp(t, "", "agent", "logout", "codex"); err != nil {
		t.Error(err)
	}
	if _, out, _, err := sp(t, "\n", "agent", "login", "claude", "--setup-token"); err == nil || !strings.Contains(err.Error(), "no setup token given") || out != "" {
		t.Errorf("an empty token: %q, %v", out, err)
	}
	if a.asked("PUT /v1/auth-profiles/claude") {
		t.Error("sent an empty token")
	}
}

func TestVolumeOutput(t *testing.T) {
	v := `{"id":"vol1","name":"site","state":"ready","size_mib":10240,"node_id":"n1","sandbox_id":"sb1","created_at":"2026-01-01T00:00:00Z"}`
	a := useServer(t, map[string]string{
		"POST /v1/volumes": "201 " + v, "GET /v1/volumes": "200 [" + v + `,{"id":"vol2","name":"free","state":"ready","size_mib":64,"node_id":"n1"}]`,
		"PATCH /v1/volumes/site": "200 " + v, "DELETE /v1/volumes/free": "204 ",
		"DELETE /v1/volumes/site": `409 {"error":"the volume site is in use","code":"volume_in_use"}`, "POST /v1/sandboxes": `201 {"id":"sb1","state":"running"}`,
	})
	_, out, _, err := sp(t, "", "volume", "ls")
	if r := rows(out); err != nil || len(r) != 2 || strings.Join(r[0][:5], "|") != "site|ready|10240 MiB|sb1|n1" || r[1][3] != "-" {
		t.Errorf("ls: %v\n%s", err, out)
	}
	if _, out, _, err := sp(t, "", "volume", "ls", "-q"); err != nil || out != "site\nfree\n" {
		t.Errorf("ls -q: %q, %v", out, err)
	}
	if _, out, _, err := sp(t, "", "volume", "create", "site", "--size", "10G"); err != nil || out != "vol1\n" || a.body("POST /v1/volumes") != `{"name":"site","size_mib":10240}` {
		t.Errorf("create: %q, %v, sent %s", out, err, a.body("POST /v1/volumes"))
	}
	if _, out, _, err := sp(t, "", "volume", "resize", "site", "--size=20G"); err != nil || out != "vol1\n" || a.body("PATCH /v1/volumes/site") != `{"size_mib":20480}` {
		t.Errorf("resize: %q, %v", out, err)
	}
	if _, out, _, err := sp(t, "", "volume", "rm", "site", "free"); out != "free\n" || err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("rm: %q, %v", out, err)
	}
	if _, _, _, err := sp(t, "", "create", "--volume", "site:/data"); err != nil || !strings.Contains(a.body("POST /v1/sandboxes"), `"volumes":[{"volume":"site","path":"/data"}]`) {
		t.Errorf("create sent %s, %v", a.body("POST /v1/sandboxes"), err)
	}
}

func TestSnapshotOutput(t *testing.T) {
	sn := `{"id":"sn1","name":"base","state":"ready","template":"dev","sandbox_id":"sb1","size_bytes":2097152,"created_at":"2026-01-01T00:00:00Z"}`
	img := `{"id":"sn2","name":"img","state":"ready","root_only":true,"image":"alpine:3","created_at":"2026-01-01T00:00:00Z"}`
	a := useServer(t, map[string]string{
		"GET /v1/snapshots": "200 [" + sn + "," + img + "]", "POST /v1/sandboxes/sb1/snapshots": "201 " + sn, "GET /v1/snapshots/base": "200 " + sn,
		"GET /v1/snapshots/base/files": `200 [{"name":"bin","is_dir":true,"mode":"drwxr-xr-x"},{"name":"a","size":7,"mode":"-rw-r--r--"}]`,
		"DELETE /v1/snapshots/base":    "204 ", "POST /v1/sandboxes/sb1/restore": `200 {"id":"sb1","state":"running"}`,
	})
	_, out, _, err := sp(t, "", "snapshot", "ls")
	if r := rows(out); err != nil || len(r) != 2 || strings.Join(r[0][:6], "|") != "base|ready|files+memory|dev|sb1|2.0 MiB" || !strings.Contains(strings.Join(r[1], "|"), "files|") || !strings.Contains(out, "alpine:3") {
		t.Errorf("ls: %v\n%s", err, out)
	}
	if _, out, _, err := sp(t, "", "snapshot", "ls", "-q"); err != nil || out != "base\nimg\n" {
		t.Errorf("ls -q: %q, %v", out, err)
	}
	var list []proto.Snapshot
	if _, out, _, err := sp(t, "", "snapshot", "ls", "--json"); err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 {
		t.Errorf("ls --json: %q, %v", out, err)
	}
	if _, out, _, err := sp(t, "", "snapshot", "save", "sb1", "--name=base", "--root-only"); err != nil || out != "sn1\n" {
		t.Errorf("save: %q, %v", out, err)
	}
	if got := a.body("POST /v1/sandboxes/sb1/snapshots"); !strings.Contains(got, `"name":"base"`) || !strings.Contains(got, `"root_only":true`) {
		t.Errorf("save sent %s", got)
	}
	var one proto.Snapshot
	if _, out, _, err := sp(t, "", "snapshot", "save", "sb1", "--name=base", "--json"); err != nil || json.Unmarshal([]byte(out), &one) != nil || one.ID != "sn1" {
		t.Errorf("save --json: %q, %v", out, err)
	}
	if _, out, _, err := sp(t, "", "snapshot", "files", "base", "/"); err != nil || !strings.Contains(out, " bin/\n") || !strings.HasSuffix(out, " a\n") {
		t.Errorf("files: %q, %v", out, err)
	}
	if _, out, _, err := sp(t, "", "snapshot", "files", "--json", "base"); err != nil || !json.Valid([]byte(out)) {
		t.Errorf("files --json: %q, %v", out, err)
	}
	// One that is not there does not stop the others.
	_, out, _, err = sp(t, "", "snapshot", "rm", "none", "base")
	if out != "base\n" || err == nil || !strings.HasPrefix(err.Error(), "none: ") {
		t.Errorf("rm: %q, %v", out, err)
	}

	// A restore loses what the sandbox has: it asks, and takes only a yes.
	for in, want := range map[string]bool{"y\n": true, "n\n": false, "": false} {
		delete(a.got, "POST /v1/sandboxes/sb1/restore")
		_, out, errOut, err := sp(t, in, "restore", "sb1", "--snapshot=base")
		if (err == nil) != want || a.asked("POST /v1/sandboxes/sb1/restore") != want || !strings.Contains(errOut, "Restore sb1 to the snapshot base of ") {
			t.Errorf("answer %q: %q %q %v", in, out, errOut, err)
		}
	}
	if _, _, _, err := sp(t, "y\n", "restore", "sb1", "--snapshot=none"); err == nil {
		t.Error("restored a snapshot that is not there")
	}
}

func TestSnapshotImportWaits(t *testing.T) {
	old := importPoll
	importPoll = time.Millisecond
	t.Cleanup(func() { importPoll = old })
	a := useServer(t, map[string]string{
		"POST /v1/snapshots/import": `202 {"id":"sn1","name":"s","state":"creating","image":"alpine"}`,
		"GET /v1/snapshots/sn1":     `200 {"id":"sn1","name":"s","state":"failed","error":"no such image"}`,
	})
	if _, out, _, err := sp(t, "", "snapshot", "import", "alpine", "--name=s"); err == nil || !strings.Contains(err.Error(), "the import failed: no such image") || out != "" {
		t.Errorf("a failure: %q, %v", out, err)
	}
	if _, out, _, err := sp(t, "", "snapshot", "import", "alpine", "--name=s", "--no-wait"); err != nil || out != "sn1\n" {
		t.Errorf("--no-wait: %q, %v", out, err)
	}
	a.set("GET /v1/snapshots/sn1", `200 {"id":"sn1","name":"s","state":"ready"}`)
	if _, out, _, err := sp(t, "", "snapshot", "import", "alpine", "--name=s"); err != nil || out != "sn1\n" {
		t.Errorf("ready: %q, %v", out, err)
	}
	// Deleted meanwhile, and a server that stays broken.
	for answer, want := range map[string]string{`404 {"error":"snapshot not found"}`: "snapshot not found", `500 {"error":"disk"}`: "disk"} {
		a.set("GET /v1/snapshots/sn1", answer)
		if _, _, _, err := sp(t, "", "snapshot", "import", "alpine", "--name=s"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", answer, err)
		}
	}
}

func TestForkOutput(t *testing.T) {
	a := useServer(t, map[string]string{"POST /v1/sandboxes/sb1/fork": `201 [{"id":"sb2"},{"id":"sb3"}]`})
	if _, out, _, err := sp(t, "", "fork", "sb1", "--count=2", "--elsewhere", "--metadata=a=b"); err != nil || out != "sb2\nsb3\n" {
		t.Errorf("%q, %v", out, err)
	}
	var req proto.ForkRequest
	if err := json.Unmarshal([]byte(a.body("POST /v1/sandboxes/sb1/fork")), &req); err != nil || req.Count != 2 || req.Elsewhere != proto.ForkElsewhere || req.Metadata["a"] != "b" {
		t.Errorf("sent %+v, %v", req, err)
	}
	var list []proto.Sandbox
	if _, out, _, err := sp(t, "", "fork", "sb1", "--count=2", "--json"); err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 {
		t.Errorf("--json: %q, %v", out, err)
	}
}

func TestStatusOutput(t *testing.T) {
	a := useServer(t, map[string]string{"GET /v1/sandboxes/sb1": `200 {"id":"sb1","state":"running","template":"dev"}`, "GET /v1/sandboxes/sb1/procs": "200 []"})
	if _, out, _, err := sp(t, "", "status", "sb1"); err != nil || !strings.Contains(out, "none running") {
		t.Errorf("no jobs: %q, %v", out, err)
	}
	// What is known is shown, though the jobs are not.
	a.set("GET /v1/sandboxes/sb1/procs", `502 {"error":"node away"}`)
	if _, out, errOut, err := sp(t, "", "status", "sb1"); err != nil || !strings.Contains(out, "running") || strings.Contains(out, "none running") || !strings.Contains(errOut, "its jobs can't be listed: ") {
		t.Errorf("jobs unknown: %q %q %v", out, errOut, err)
	}
	for body, want := range map[string]string{
		`{"id":"sb1","state":"lost","state_reason":"its node went away"}`: "lost: its node went away",
		`{"id":"sb1","state":"paused"}`:                                   "paused: the next command wakes it",
		`{"id":"sb1","state":"paused","pause_reason":"user"}`:             "sp resume sb1",
	} {
		a.set("GET /v1/sandboxes/sb1", "200 "+body)
		delete(a.got, "GET /v1/sandboxes/sb1/procs")
		if _, out, _, err := sp(t, "", "status", "sb1"); err != nil || !strings.Contains(out, want) {
			t.Errorf("%s: %q, %v", body, out, err)
		}
		if a.asked("GET /v1/sandboxes/sb1/procs") {
			t.Errorf("%s: asked for its jobs, which wakes it", body)
		}
	}
}

func TestTemplatesOutput(t *testing.T) {
	useServer(t, map[string]string{"GET /v1/templates": "200 null"})
	if _, out, _, err := sp(t, "", "templates", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("none: %q, %v", out, err)
	}
}

func TestDesktopOutput(t *testing.T) {
	const execPath = "POST /v1/sandboxes/sb1/exec"
	a := useServer(t, map[string]string{execPath: `200 {"exit_code":0}`, "POST /v1/sandboxes/sb1/desktop/stream": `200 {"url":"https://x.test/s"}`,
		"DELETE /v1/sandboxes/sb1/desktop/stream": "204 ", "GET /v1/sandboxes/sb1/desktop/screenshot": "200 PNG"})
	if _, out, _, err := sp(t, "", "desktop", "--stream", "--view-only=false", "--ttl=5m", "sb1"); err != nil || out != "https://x.test/s\n" {
		t.Errorf("--stream: %q, %v", out, err)
	}
	if got := a.body("POST /v1/sandboxes/sb1/desktop/stream"); !strings.Contains(got, `"view_only":false`) || !strings.Contains(got, `"ttl_sec":300`) {
		t.Errorf("asked for %s", got)
	}
	if _, out, _, err := sp(t, "", "desktop", "--revoke", "sb1"); err != nil || out != "" {
		t.Errorf("--revoke: %q, %v", out, err)
	}
	if _, _, _, err := sp(t, "", "desktop", "--stop", "sb1"); err != nil || !strings.Contains(a.body(execPath), `"stop"`) {
		t.Errorf("--stop: %v, ran %s", err, a.body(execPath))
	}
	if _, out, _, err := sp(t, "", "desktop", "screenshot", "sb1"); err != nil || out != "PNG" {
		t.Errorf("screenshot: %q, %v", out, err)
	}
	// Without a preview the link can't be made, and nothing is printed for one.
	if _, out, _, err := sp(t, "", "desktop", "sb1"); err == nil || out != "" {
		t.Errorf("no link: %q, %v", out, err)
	}
	for answer, want := range map[string]string{
		`200 {"exit_code":-1,"error":"exec: \"x\": executable file not found in $PATH"}`: "has no desktop",
		`400 {"error":"there is no user desktop"}`:                                       "has no desktop",
		`200 {"exit_code":-1,"timed_out":true}`:                                          "no answer after",
		`200 {"exit_code":-1,"error":"fork: no memory"}`:                                 "desktop start: fork: no memory",
		`200 {"exit_code":3,"stderr":"no display\n"}`:                                    "failed with exit code 3: no display",
	} {
		a.set(execPath, answer)
		if _, out, _, err := sp(t, "", "desktop", "sb1"); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: %q, %v", answer, out, err)
		}
	}
}

func TestWebhookOutput(t *testing.T) {
	old := webhookTestWait
	t.Cleanup(func() { webhookTestWait = old })
	a := useServer(t, map[string]string{
		"GET /v1/webhooks":                `200 [{"id":"wh1","url":"https://a.test","disabled":true},{"id":"wh2","url":"https://b.test","events":["a","b"]}]`,
		"POST /v1/webhooks/wh1/rotate":    `200 {"id":"wh1","secret":"new-secret","previous_secret_expires_at":"2026-01-02T00:00:00Z"}`,
		"POST /v1/webhooks/wh1/test":      `202 {"id":"wd1","state":"pending"}`,
		"GET /v1/webhooks/wh1/deliveries": `200 [{"id":"wd0","state":"delivered"},{"id":"wd1","state":"pending","error":"connection refused"}]`,
	})
	_, out, _, err := sp(t, "", "webhook", "ls")
	if r := rows(out); err != nil || len(r) != 2 || strings.Join(r[0][:3], "|") != "wh1|disabled|all" || strings.Join(r[1][:3], "|") != "wh2|enabled|a,b" {
		t.Errorf("ls: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"webhook", "ls", "--json"}, {"webhook", "deliveries", "--json", "wh1"}} {
		if _, out, _, err := sp(t, "", args...); err != nil || !json.Valid([]byte(out)) {
			t.Errorf("%q: %q, %v", args, out, err)
		}
	}
	if _, out, errOut, err := sp(t, "", "webhook", "rotate", "wh1"); err != nil || out != "new-secret\n" || !strings.Contains(errOut, "The old secret signs too until 2026-01-0") {
		t.Errorf("rotate: %q %q %v", out, errOut, err)
	}
	// A first try that failed is the answer: no need to wait for the next ones.
	if _, _, _, err := sp(t, "", "webhook", "test", "wh1"); err == nil || !strings.Contains(err.Error(), "the test did not arrive: connection refused") {
		t.Errorf("test: %v", err)
	}
	webhookTestWait = time.Nanosecond
	if _, _, _, err := sp(t, "", "webhook", "test", "wh1"); err == nil || !strings.Contains(err.Error(), "no answer after") {
		t.Errorf("test without an answer: %v", err)
	}
	webhookTestWait = old
	a.set("GET /v1/webhooks/wh1/deliveries", `500 {"error":"broken"}`)
	if _, _, _, err := sp(t, "", "webhook", "test", "wh1"); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("test on a broken server: %v", err)
	}
}

func TestJobsOnAnOldImage(t *testing.T) {
	a := useServer(t, map[string]string{"GET /v1/sandboxes/sb1/procs": `200 [{"pid":4,"running":false}]`, "GET /v1/sandboxes/sb1/procs/4/log": "404 404 page not found"})
	if code, _, _, err := sp(t, "", "jobs", "logs", "sb1", "4"); code == 0 || err == nil || !strings.Contains(err.Error(), "sp rebuild") {
		t.Errorf("no route: %d, %v", code, err)
	}
	a.set("GET /v1/sandboxes/sb1/procs/4/log", `404 {"error":"its log was deleted"}`)
	if _, _, _, err := sp(t, "", "jobs", "logs", "sb1", "4"); err == nil || strings.Contains(err.Error(), "sp rebuild") {
		t.Errorf("no log: %v", err)
	}
	a.set("GET /v1/sandboxes/sb1/procs", "200 null")
	if _, out, _, err := sp(t, "", "jobs", "ls", "--json", "sb1"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("no jobs: %q, %v", out, err)
	}
}

func TestRebuildAsks(t *testing.T) {
	const path = "POST /v1/sandboxes/sb1/rebuild"
	a := useServer(t, map[string]string{"GET /v1/sandboxes/sb1": `200 {"id":"sb1","state":"running","template":"dev"}`, path: `202 {"id":"sb1","state":"running"}`})
	_, _, errOut, err := sp(t, "no\n", "rebuild", "--keep=/srv", "sb1")
	if err == nil || a.asked(path) || !strings.Contains(errOut, "Rebuild sb1 from the template dev?") || !strings.Contains(errOut, "/srv") {
		t.Errorf("no: %q, %v", errOut, err)
	}
	if _, _, _, err := sp(t, "y\n", "rebuild", "--keep=/srv", "--no-wait", "sb1"); err != nil || !strings.Contains(a.body(path), "/srv") {
		t.Errorf("yes: %v, sent %s", err, a.body(path))
	}
	if _, _, _, err := sp(t, "y\n", "rebuild", "sb2"); err == nil || !strings.Contains(err.Error(), "HTTP 404") && !strings.Contains(err.Error(), "404") {
		t.Errorf("one that is not there: %v", err)
	}
}

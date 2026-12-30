//go:build linux || darwin

package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// brokenOutput is a stdout whose reader is gone.
type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// sp run makes a sandbox for one command: nothing is run without one, and what
// the flags name has to be there.
func TestRunRefusals(t *testing.T) {
	dir := t.TempDir()
	env := []string{"SAFEPIT_CLUSTER_SECRET=", "SAFEPIT_DATA_DIR=" + dir}
	for _, tc := range []struct {
		code int
		want string
		args []string
	}{
		{2, "usage: sp run [flags] -- <cmd>", nil},
		{1, "--env-file: ", []string{"--env-file", filepath.Join(dir, "none"), "true"}},
		{1, "a name is empty", []string{"--secret", ",", "true"}},
		{1, "--secret: ", []string{"--secret", "k", "true"}}, // no server was here
	} {
		if code, out, errOut := spProcess(t, env, append([]string{"run"}, tc.args...)...); code != tc.code || out != "" || !strings.Contains(errOut, tc.want) {
			t.Errorf("%q: exit %d, %q, %s", tc.args, code, out, errOut)
		}
	}
	if left := leftIn(t, dir); len(left) != 0 {
		t.Errorf("a refused run left %v", left)
	}
}

// One argument with shell signs is a line for the shell; its streams stay
// apart and its exit code is that of sp.
func TestRunAShellLine(t *testing.T) {
	setupTestHome(t)
	code, out, errOut, err := sp(t, "", "run", "echo a; echo b >&2; exit 3")
	if err != nil || code != 3 || out != "a\n" || errOut != "b\n" {
		t.Errorf("exit %d, %q, %q, %v", code, out, errOut, err)
	}
}

// What a gateway answers to sp run when it makes no sandbox.
func TestRunSandboxThatIsNotMade(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "full", http.StatusConflict) }))
	defer srv.Close()
	if _, err := createSandbox(t.Context(), srv.Client(), srv.URL, testKey, proto.CreateSandboxRequest{}); err == nil || err.Error() != "create sandbox: http 409: full" {
		t.Errorf("refused: %v", err)
	}
	srv.Close()
	if _, err := createSandbox(t.Context(), http.DefaultClient, srv.URL, testKey, proto.CreateSandboxRequest{}); err == nil {
		t.Error("no error without a gateway")
	}
}

// Output that nobody can read any more is an error of sp, not a success of the
// command.
func TestOutputThatCannotBeWritten(t *testing.T) {
	const run = "POST /v1/sandboxes/sb1/exec"
	a := useServer(t, map[string]string{run: "200 data: {\"type\":\"stdout\",\"data\":\"x\"}\n\ndata: {\"type\":\"exit\"}\n\n"})
	old, oldErr := cliOut, cliErr
	defer func() { cliOut, cliErr = old, oldErr }()
	cliOut, cliErr = brokenOutput{}, io.Discard
	for _, args := range [][]string{{"sb1", "true"}, {"--json", "sb1", "true"}} {
		if args[0] == "--json" {
			a.set(run, `200 {"exit_code":0}`)
		}
		if code, err := cmdExec(args); code != exitTrouble || err == nil || !strings.Contains(err.Error(), "cannot write") {
			t.Errorf("%q: exit %d, %v", args, code, err)
		}
	}
	a.set("GET /v1/sandboxes/sb1/files", "200 x")
	if err := cmdCp([]string{"sb1:/f", "-"}); err == nil || !strings.Contains(err.Error(), "closed pipe") {
		t.Errorf("cp: %v", err)
	}
}

// The limits of a file of variables, which is read before a sandbox is made.
func TestVariableFilesThatAreRefused(t *testing.T) {
	a := useServer(t, map[string]string{})
	dir := t.TempDir()
	big := filepath.Join(dir, "big")
	writeFile(t, big, strings.Repeat("#", maxVarsFile+1), 0o600)
	for path, want := range map[string]string{big: "is larger than 1 MiB", dir: "is a directory", filepath.Join(dir, "none"): "no such file"} {
		if _, _, _, err := sp(t, "", "create", "--env-file", path); err == nil || !strings.HasPrefix(err.Error(), "--env-file: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
	}
	if a.asked("POST /v1/sandboxes") {
		t.Error("a sandbox was made")
	}
}

// A setup file that cannot be brought to an end, and what becomes of the
// sandbox: deleted, or named when that fails too.
func TestSetupFileThatDoesNotRun(t *testing.T) {
	const put, run, del = "PUT /v1/sandboxes/sb1/files", "POST /v1/sandboxes/sb1/exec", "DELETE /v1/sandboxes/sb1"
	const noExit = "data: {\"type\":\"exit\",\"exit_code\":-1}\n\n"
	script := scriptFile(t, "true")
	for name, tc := range map[string]struct {
		answers map[string]string
		want    []string
	}{
		"not uploaded":     {map[string]string{put: `500 {"error":"no disk"}`, del: "204 "}, []string{"upload the setup file: ", "no disk", "was deleted"}},
		"refused":          {map[string]string{put: "200 {}", run: `500 {"error":"no node"}`, del: "204 "}, []string{"the setup file: ", "no node", "was deleted"}},
		"without an end":   {map[string]string{put: "200 {}", run: "200 data: {\"type\":\"error\",\"data\":\"too \\u001b[31mlong\\n\"}\n\n" + noExit, del: "204 "}, []string{"did not finish: too", "was deleted"}},
		"without a reason": {map[string]string{put: "200 {}", run: "200 data: {\"type\":\"stdout\",\"data\":\"half a line\"}\n\n" + noExit, del: "204 "}, []string{"it could not start, or took too long"}},
		"not deleted":      {map[string]string{put: `500 {"error":"no disk"}`, del: `500 {"error":"no node"}`}, []string{"no disk", "sb1 is still there", "no node"}},
	} {
		tc.answers["POST /v1/sandboxes"] = `201 {"id":"sb1","state":"running"}`
		useServer(t, tc.answers)
		_, out, errOut, err := sp(t, "", "create", "--setup-file", script)
		if err == nil || out != "" {
			t.Errorf("%s: %q, %v", name, out, err)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", name, err, want)
			}
		}
		if strings.Contains(err.Error(), "\x1b") {
			t.Errorf("%s: an escape in %q", name, err)
		}
		if name == "without a reason" && !strings.HasSuffix(errOut, "half a line\n") {
			t.Errorf("the line of the script was not ended: %q", errOut)
		}
	}
}

// The configuration of an agent that is not a file, or that changes all the
// time, is left alone.
func TestAgentConfigsThatCannotBeEdited(t *testing.T) {
	a := useServer(t, map[string]string{})
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	writeFile(t, file, "", 0o600)
	for _, d := range []string{"isdir/.mcp.json", "inloop"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(".mcp.json", filepath.Join(dir, "inloop", ".mcp.json")); err != nil {
		t.Fatal(err)
	}
	for d, want := range map[string]string{"file": "is not a directory", "none": "no such file", "isdir": "is not a regular file", "inloop": "too many"} {
		if _, out, _, err := sp(t, "", "mcp", "install", "--dir", filepath.Join(dir, d), "claude"); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: %q, %v, want %q", d, out, err, want)
		}
	}
	if len(a.got) != 0 {
		t.Errorf("the server was asked: %v", a.got)
	}

	// The agent writes its file each time between the reading and the writing.
	text := "0"
	changed, err := editConfig(file, false, func([]byte) ([]byte, error) {
		text += "0"
		return []byte("mine"), os.WriteFile(file, []byte(text), 0o600)
	})
	if err == nil || !strings.Contains(err.Error(), "keeps changing") || changed {
		t.Errorf("a file that keeps changing: %v, %v", changed, err)
	}
	if got := readFile(t, file); got != text {
		t.Errorf("what the agent wrote is lost: %q", got)
	}
}

// A JSON file on one line, or with blank lines, is still what it was around the
// new server.
func TestMCPConfigKeepsItsForm(t *testing.T) {
	srv := mcpServer{name: "safepit", url: "http://h/mcp", keyVar: "K"}
	for old, want := range map[string]string{
		"{\n\n  \"a\": 1\n}\n":    "{\n\n  \"a\": 1,\n\n  \"mcpServers\": {\n    \"safepit\": {",
		`{"a":1}`:                 `{"a":1,"mcpServers":{"safepit":{`,
		"\n":                      "{\n  \"mcpServers\": {\n    \"safepit\": {",
		`{"mcpServers":{"x":{}}}`: `{"mcpServers":{"x":{},"safepit":{`,
	} {
		got, err := mcpAgents["cursor"].edit([]byte(old), srv)
		if err != nil || !strings.HasPrefix(string(got), want) {
			t.Errorf("%q became, with %v,\n%s\nwant at its start\n%s", old, err, got, want)
			continue
		}
		if again, err := mcpAgents["cursor"].edit(got, srv); err != nil || string(again) != string(got) {
			t.Errorf("%q: the second time: %v\n%s", old, err, again)
		}
	}
}

// What a server answers to sp connect that is no installation to use.
func TestConnectToAServerWithoutAKey(t *testing.T) {
	setupTestHome(t)
	fakeSelf(t)
	for name, tc := range map[string]struct{ key, listen, want string }{
		"an empty key":   {"", "127.0.0.1:8080", "didn't answer with an API key"},
		"no address":     {testKey, "somewhere", `SAFEPIT_LISTEN is not an address: "somewhere"`},
		"nothing at all": {testKey, "", "SAFEPIT_LISTEN is not an address"},
	} {
		fakeSSH(t, tc.listen, "", tc.key)
		t.Setenv("FAKE_USER", "root")
		if _, _, err := connectCLI(t, "root@vps"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if cfg, _, _ := cliLoadConfig(); cfg != (cliConfig{}) {
			t.Errorf("%s: saved %+v", name, cfg)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, _, err := connectCLI(t, "root@vps"); err == nil || !strings.HasPrefix(err.Error(), "ssh: ") {
		t.Errorf("without ssh on this computer: %v", err)
	}
}

// Connected, but another server is what this shell uses: sp says so.
func TestConnectWarnsAboutTheShell(t *testing.T) {
	a := startCLIApp(t)
	fakeSelf(t)
	u, err := url.Parse(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	fakeSSH(t, "0.0.0.0:"+u.Port(), "", a.APIKey)
	t.Setenv("SAFEPIT_URL", "http://other.test")
	out, errOut, err := connectCLI(t, "me@vps")
	if err != nil {
		t.Fatalf("%v: %s", err, errOut)
	}
	if !strings.Contains(out, "through SSH") || !strings.Contains(errOut, "SAFEPIT_URL is set in this shell and wins") || strings.Contains(errOut, "SAFEPIT_API_KEY is set") {
		t.Errorf("%s\n%s", out, errOut)
	}
	t.Setenv("SAFEPIT_URL", "")
	if _, out, _, err := sp(t, "", "whoami"); err != nil || !strings.Contains(out, "on me@vps, through SSH") {
		t.Errorf("whoami: %v\n%s", err, out)
	}
}

// Releases that are not what they say, and a server that is out of order.
func TestUpgradeFromABadPlace(t *testing.T) {
	in := installSP(t, "0.2.0")
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.3.0": release("v0.3.0")}, latest: "v0.3.0"}
	g.serve(t)
	g.file = func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusBadGateway) }
	_, err := runUpgrade(t)
	wantErr(t, err, "GitHub answered with HTTP 502 for SHA256SUMS")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	replace(t, &upgradeRepo, srv.URL+"/o/r")
	replace(t, &upgradeTransport, srv.Client().Transport)
	_, err = runUpgrade(t)
	wantErr(t, err, "GitHub answered with HTTP 503; try again later")

	dir := t.TempDir()
	t.Setenv("SAFEPIT_DOWNLOAD_URL", "file://"+dir)
	_, err = runUpgrade(t)
	wantErr(t, err, "no such file")
	for name, body := range release("vnext") { // a build that has no version
		writeFile(t, filepath.Join(dir, name), body, 0o644)
	}
	_, err = runUpgrade(t)
	wantErr(t, err, `has sp "next", which cannot be compared`)
	in.has(t, "0.2.0")

	// Another build of the same version is not called an upgrade.
	rel := fakeRelease{upgradeAsset: fakeSP("0.2.0") + "# again\n"}
	rel["SHA256SUMS"] = sumsOf(rel)
	for name, body := range rel {
		writeFile(t, filepath.Join(dir, name), body, 0o644)
	}
	out, err := runUpgrade(t)
	if err != nil || !strings.Contains(out, "with another build of sp 0.2.0") {
		t.Errorf("another build: %q, %v", out, err)
	}
	if got := readFile(t, in.exe); got != rel[upgradeAsset] {
		t.Errorf("installed %q", got)
	}
}

// A unit whose file is gone runs nothing; one that cannot be read may.
func TestUpgradeWithUnitsThatCannotBeRead(t *testing.T) {
	in := installSP(t, "0.2.0")
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.3.0": release("v0.3.0")}, latest: "v0.3.0"}
	g.serve(t)
	units := t.TempDir()
	upgradeUnitDirs = []string{units}
	unit := filepath.Join(units, "safepit-server.service")
	if err := os.Mkdir(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := runUpgrade(t)
	wantErr(t, err, "cannot tell whether a Safepit server runs this sp")
	in.has(t, "0.2.0")
	if err := errors.Join(os.Remove(unit), os.Symlink("gone", unit)); err != nil {
		t.Fatal(err)
	}
	if _, err := runUpgrade(t); err != nil {
		t.Fatal(err)
	}
	in.has(t, "0.3.0")
}

// A rebuild whose sandbox is gone ends at once.
func TestRebuildThatNobodyCanFollow(t *testing.T) {
	const sandbox = "/v1/sandboxes/sb1"
	replace(t, &rebuildPoll, time.Millisecond)
	for name, tc := range map[string]struct{ start, later, want string }{
		"lost":    {`202 {"id":"sb1","state":"lost","state_reason":"no \u001b[31mnode"}`, "", "sandbox sb1 was lost: no"},
		"deleted": {`202 {"id":"sb1","rebuild":{"state":"running","step":"copy"}}`, `404 {"error":"no such sandbox"}`, "no such sandbox"},
	} {
		useServer(t, map[string]string{"POST " + sandbox + "/rebuild": tc.start, "GET " + sandbox: tc.later})
		if _, _, _, err := sp(t, "", "rebuild", "-y", "sb1"); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "\x1b") {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	old := cliIn
	defer func() { cliIn = old }()
	cliIn = null
	if err := askYes("Go on? "); err == nil || !strings.Contains(err.Error(), "pass -y") {
		t.Errorf("with nobody to ask: %v", err)
	}
}

// The browser of a login gets an error when codex gives none of its own pages.
func TestCodexCallbackWithoutAnAnswer(t *testing.T) {
	a := useServer(t, map[string]string{})
	c, err := cliNewClient(os.Getenv("SAFEPIT_URL"), testKey)
	if err != nil {
		t.Fatal(err)
	}
	for ran, want := range map[string]string{
		`500 {"error":"no node"}`:                "codex did not answer",
		`200 {"exit_code":7}`:                    "codex did not answer",
		`200 {"exit_code":0,"stdout":"no HTTP"}`: "can't be read",
	} {
		a.set("POST /v1/sandboxes/sb1/exec", ran)
		w := httptest.NewRecorder()
		callbackHandler(c, "sb1").ServeHTTP(w, httptest.NewRequest("GET", "http://localhost:1455/auth/callback?code=x", nil))
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %q", ran, w.Code, w.Body)
		}
	}
}

// What the firewall of a sandbox says about private addresses and credentials.
func TestFirewallShowsItsRules(t *testing.T) {
	no, yes := false, true
	for _, tc := range []struct {
		info proto.EgressInfo
		want []string
	}{
		{proto.EgressInfo{AllowDomains: []string{"a.test", "b.test"}, BlockPrivate: &no}, []string{"a.test, b.test", "allowed"}},
		{proto.EgressInfo{BlockPrivate: &yes, Credentials: []proto.CredentialInfo{{Domain: "api.test", Header: "X-Key", AllowHTTP: true}}},
			[]string{"nothing", "blocked", "api.test (X-Key, also over http)"}},
		{proto.EgressInfo{Credentials: []proto.CredentialInfo{{Domain: "api.test", Header: "X-Key", Secret: "api"}, {Domain: "old.test", Header: "X-Key", Secret: "old", Gone: true}}},
			[]string{"api.test (X-Key, from the secret api), old.test (X-Key, from the secret old, which was deleted: refused)"}},
		{proto.EgressInfo{UpgradeHTTPS: []string{"c.test"}, InterceptTLS: true}, []string{"as its node is set", "c.test", "https intercepted"}},
	} {
		out, _, err := runCLI(t, "", func() error { return printEgress(tc.info, false) })
		for _, w := range tc.want {
			if err != nil || !strings.Contains(out, w) {
				t.Errorf("%v, no %q in\n%s", err, w, out)
			}
		}
	}
}

// A secret that goes to several places can't be moved by one half of a place.
func TestSecretWithSeveralPlaces(t *testing.T) {
	old := &gateway.SecretConfig{Bindings: []gateway.Binding{{Domain: "a.test", Header: "X-A"}, {Domain: "b.test", Header: "X-B"}}}
	if _, err := (&secretFlags{domain: "c.test"}).config(old); err == nil || !strings.Contains(err.Error(), "say all of them with --bind") {
		t.Errorf("only --domain: %v", err)
	}
	if c, err := (&secretFlags{domain: "c.test", header: "X-C"}).config(old); err != nil || len(c.Bindings) != 1 || c.Bindings[0].Domain != "c.test" || c.Bindings[0].Header != "X-C" {
		t.Errorf("both: %+v, %v", c, err)
	}
}

// A skill file that is a folder is not replaced.
func TestSkillsInstallOverAFolder(t *testing.T) {
	setupTestHome(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "safepit", "SKILL.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdSkills([]string{"install", "-y", "--dir", dir}) }); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("a folder: %v", err)
	}
}

// A connection that commands share needs a folder that only the user can open.
func TestSSHShareNeedsAFolderOfItsOwn(t *testing.T) {
	home := setupTestHome(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, cache, "", 0o600) // a file in its place
	if s, err := newSSHShare("me@vps"); s != nil || err != nil {
		t.Errorf("without a folder: %+v, %v", s, err)
	}
	dir := filepath.Join(cache, "safepit")
	if err := errors.Join(os.Remove(cache), os.MkdirAll(dir, 0o700), os.Chmod(dir, 0o755)); err != nil {
		t.Fatal(err)
	}
	if s, err := newSSHShare("me@vps"); s != nil || err != nil {
		t.Errorf("one that others can read: %+v, %v", s, err)
	}
}

// sp tunnel --listen says where it listens, and gives the reason of a
// connection that the server refuses while it goes on, until Ctrl-C.
func TestTunnelListenGoesOnAfterARefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"no such \u001b[31msandbox"}`)
	}))
	defer srv.Close()
	home := setupTestHome(t)
	raw, err := json.Marshal([]string{"tunnel", "--listen", "127.0.0.1:0", "sb1", "80"})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUsageHelper$")
	cmd.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(raw), "HOME="+home, "SAFEPIT_URL="+srv.URL, "SAFEPIT_API_KEY="+testKey)
	var errOut lockedBuffer
	cmd.Stderr = &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var addr string
	eventually(t, "the address", func() bool {
		_, rest, _ := strings.Cut(errOut.String(), "forwarding ")
		addr, _, _ = strings.Cut(rest, " ")
		return addr != ""
	})
	for range 2 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(20 * time.Second))
		if n, err := c.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
			t.Errorf("the connection: %d bytes, %v", n, err)
		}
		c.Close()
	}
	// The connection ends before its reason is written.
	eventually(t, "both reasons", func() bool { return strings.Count(errOut.String(), "no such") >= 2 })
	if s := errOut.String(); strings.Contains(s, "\x1b") || strings.Count(s, "no such") != 2 {
		t.Errorf("said %q", s)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("after Ctrl-C: %v", err)
	}
}

// Without a command sp shows what there is, as a failure; asked for its
// version it says only that.
func TestSPWithoutACommand(t *testing.T) {
	for want, args := range map[string][]string{"create": nil, "usage: SAFEPIT_JOIN_TOKEN=": {"join"}} {
		code, out, errOut := spProcess(t, []string{"SAFEPIT_GATEWAY_URL=", "SAFEPIT_JOIN_TOKEN="}, args...)
		if code == 0 || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("sp %q: exit %d, %q, %s", args, code, out, errOut)
		}
	}
	if code, out, _ := spProcess(t, nil, "version"); code != 0 || out != "safepit "+version+"\n" {
		t.Errorf("sp version: exit %d, %q", code, out)
	}
}

// An upload that the server refuses in the middle ends with its reason.
func TestCpUploadThatTheServerRefuses(t *testing.T) {
	a := useServer(t, map[string]string{"GET /v1/sandboxes/sb1/files/list": `404 {"error":"none"}`, "PUT /v1/sandboxes/sb1/files": `507 {"error":"the disk is full"}`})
	dir := filepath.Dir(writeTemp(t))
	for _, args := range [][]string{{"-", "sb1:/f"}, {filepath.Join(dir, "f"), "sb1:/f"}, {"-r", dir, "sb1:/d"}} {
		if _, _, _, err := sp(t, "x", append([]string{"cp"}, args...)...); err == nil || !strings.Contains(err.Error(), "the disk is full") {
			t.Errorf("%q: %v", args, err)
		}
	}
	// Whether the destination is a directory is not known: nothing is sent.
	a.set("GET /v1/sandboxes/sb1/files/list", `500 {"error":"no node"}`)
	a.set("PUT /v1/sandboxes/sb1/files", "200 {}")
	a.mu.Lock()
	clear(a.got)
	a.mu.Unlock()
	for _, args := range [][]string{{"-", "sb1:/f"}, {filepath.Join(dir, "f"), "sb1:/f"}, {"-r", dir, "sb1:/d"}} {
		if _, _, _, err := sp(t, "x", append([]string{"cp"}, args...)...); err == nil || !strings.Contains(err.Error(), "cannot tell whether") {
			t.Errorf("%q: %v", args, err)
		}
	}
	if a.asked("PUT /v1/sandboxes/sb1/files") {
		t.Error("a file was sent")
	}
}

// A mode that the sandbox does not list becomes that of a plain file, not one
// that lets everybody write.
func TestCpModeThatIsNotListed(t *testing.T) {
	a := useServer(t, map[string]string{"GET /v1/sandboxes/sb1/files": "200 x"})
	for _, list := range []string{`500 {"error":"no node"}`, `200 []`, `200 [{"name":"f","mode":"Lrwxrwxrwx"}]`} {
		a.set("GET /v1/sandboxes/sb1/files/list", list)
		f := filepath.Join(t.TempDir(), "f")
		if _, _, _, err := sp(t, "", "cp", "sb1:/f", f); err != nil {
			t.Errorf("%s: %v", list, err)
			continue
		}
		wantMode(t, f, 0o644)
	}
}

// A command without an exit code and without a reason still says that it has
// not run to its end.
func TestExecWithoutAnExitCode(t *testing.T) {
	useServer(t, map[string]string{"POST /v1/sandboxes/sb1/exec": "200 data: {\"type\":\"exit\",\"exit_code\":-1}\n\n"})
	if code, _, errOut, err := sp(t, "", "exec", "sb1", "true"); err != nil || code == 0 || !strings.Contains(errOut, "failed to start or timed out") {
		t.Errorf("exit %d, %v: %s", code, err, errOut)
	}
}

// --template wins over what the devcontainer asks for.
func TestCreateTemplateWinsOverTheDevcontainer(t *testing.T) {
	file := filepath.Join(t.TempDir(), "devcontainer.json")
	writeFile(t, file, `{"image":"debian","remoteUser":"root"}`, 0o600)
	a := useServer(t, map[string]string{"POST /v1/sandboxes": `201 {"id":"sb1","state":"running"}`, "POST /v1/sandboxes/sb1/exec": `200 {"exit_code":0}`})
	for want, args := range map[string][]string{`"template":"base"`: nil, `"template":"desktop"`: {"--template", "desktop"}} {
		if _, _, errOut, err := sp(t, "", append([]string{"create", "--devcontainer=" + file}, args...)...); err != nil || !strings.Contains(a.body("POST /v1/sandboxes"), want) {
			t.Errorf("%q: %v, sent %s; %s", args, err, a.body("POST /v1/sandboxes"), errOut)
		}
	}
}

// A sandbox whose image lacks the user of the file and dev runs its commands
// as root.
func TestDevcontainerWithoutItsUser(t *testing.T) {
	a := useServer(t, map[string]string{"POST /v1/sandboxes/sb1/exec": `200 {"exit_code":1}`})
	c, err := cliNewClient(os.Getenv("SAFEPIT_URL"), testKey)
	if err != nil {
		t.Fatal(err)
	}
	if u, err := (&devcontainer{user: "node"}).findUser(t.Context(), "", c, "sb1"); u != "" || err != nil {
		t.Errorf("neither is there: %q, %v", u, err)
	}
	if got := a.body("POST /v1/sandboxes/sb1/exec"); !strings.Contains(got, `"dev"`) {
		t.Errorf("dev was not tried: %s", got)
	}
	a.set("POST /v1/sandboxes/sb1/exec", `500 {"error":"no node"}`)
	if _, err := (&devcontainer{}).findUser(t.Context(), "", c, "sb1"); err == nil {
		t.Error("a server without an answer means root")
	}
}

// A size that waits for a restart is in the status, with how to get it.
func TestStatusShowsTheNextSize(t *testing.T) {
	useServer(t, map[string]string{"GET /v1/sandboxes/sb1/status": `200 {"id":"sb1","state":"running","next_size":{"vcpus":4,"memory_mib":2048,"disk_mib":4096}}`,
		"GET /v1/sandboxes/sb1": `200 {"id":"sb1","state":"running","next_size":{"vcpus":4,"memory_mib":2048,"disk_mib":4096}}`})
	if _, out, _, err := sp(t, "", "status", "sb1"); err != nil || !strings.Contains(out, "4 vCPUs, 2048 MiB of memory, 4096 MiB of disk, after a restart: sp resize sb1 --restart") {
		t.Errorf("%v\n%s", err, out)
	}
}

// A secret that this store can't show the places of is still in the list.
func TestSecretListWithAnUnreadableRow(t *testing.T) {
	dir := secretDir(t)
	if _, _, err := secretCmd(t, canary, "set", "claude", "--provider", "anthropic", "--data-dir", dir); err != nil {
		t.Fatal(err)
	}
	row := secretsIn(t, dir)[0]
	row.Config = "{"
	withStore(t, dir, func(st store.Store) {
		if err := st.PutSecret(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	})
	out, _, err := secretCmd(t, "", "ls", "--data-dir", dir)
	if err != nil || !strings.Contains(out, "claude") || !strings.Contains(out, "unreadable") {
		t.Errorf("%v\n%s", err, out)
	}
}

// A rebuild that was running when the server stopped answering isn't waited for
// for ever.
func TestRebuildOfAServerThatIsGone(t *testing.T) {
	replace(t, &rebuildPoll, time.Millisecond)
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			io.WriteString(w, `{"id":"sb1","state":"running","rebuild":{"state":"running","step":"copying the files"}}`)
			return
		}
		if asked.Add(1) > 20*maxMisses {
			t.Error("still asking")
			io.WriteString(w, `{"id":"sb1","state":"running","rebuild":{"state":"done"}}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", testKey)
	captureCLI(t, nil)
	if err := cmdRebuild([]string{"-y", "sb1"}); err == nil {
		t.Error("no error")
	}
}

// A directory below hundreds of others costs a moment: a sandbox chooses how
// deep the tree is that sp cp -r copies.
func TestMkdirAllDeep(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rel, start := "", time.Now()
	for range 400 {
		rel = filepath.Join(rel, "d")
		if err := rootMkdirAll(root, rel, 0o700); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 15*time.Second {
			t.Fatalf("%d levels took %s", strings.Count(rel, "d"), time.Since(start))
		}
	}
	if info, err := root.Stat(rel); err != nil || !info.IsDir() {
		t.Errorf("%v, %v", info, err)
	}
}

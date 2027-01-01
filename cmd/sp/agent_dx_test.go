package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// What an agent types first has to work, and what doesn't work has to say what
// does. These tests run sp as a process, as an agent does.

// spProcess runs `sp args...` with the environment env on top of an empty home.
func spProcess(t *testing.T, env []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	home := t.TempDir()
	c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageHelper$")
	c.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(raw), "HOME="+home, "XDG_CONFIG_HOME="+home,
		"SAFEPIT_URL=", "SAFEPIT_API_KEY=", "CLAUDE_CONFIG_DIR=", "CODEX_HOME=")
	c.Env = append(c.Env, env...)
	var out, errOut bytes.Buffer
	c.Stdout, c.Stderr = &out, &errOut
	var ee *exec.ExitError
	if err := c.Run(); err != nil && !errors.As(err, &ee) || ctx.Err() != nil {
		t.Fatalf("sp %q: %v", args, err)
	}
	return c.ProcessState.ExitCode(), out.String(), errOut.String()
}

// answers is a server that answers "<METHOD> <path>" with a status and a body,
// and all else as a server that lacks the route. It keeps the bodies it got.
type answers struct {
	mu   sync.Mutex
	have map[string]string
	got  map[string]string
}

func (a *answers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.Path
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got[key] = string(b)
	answer, ok := a.have[key]
	if !ok {
		http.NotFound(w, r)
		return
	}
	status, body, _ := strings.Cut(answer, " ")
	code, _ := strconv.Atoi(status)
	if strings.HasPrefix(body, "data:") {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.WriteHeader(code)
	io.WriteString(w, body)
}

func (a *answers) body(key string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.got[key]
}

func (a *answers) asked(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.got[key]
	return ok
}

const testKey = "sp_a_key_for_tests"

// answering returns the environment of an sp that uses such a server.
func answering(t *testing.T, have map[string]string) (*answers, []string) {
	t.Helper()
	a := &answers{have: have, got: map[string]string{}}
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	return a, []string{"SAFEPIT_URL=" + srv.URL, "SAFEPIT_API_KEY=" + testKey}
}

func TestExecTakesTheCommandAsItIs(t *testing.T) {
	t.Parallel()
	a, env := answering(t, map[string]string{"POST /v1/sandboxes/sb1/exec": "200 data: {\"type\":\"exit\"}\n\n"})
	for _, tc := range []struct{ args, want []string }{
		{[]string{"sb1", "ls"}, []string{"ls"}},
		{[]string{"sb1", "ls", "-la", "--color"}, []string{"ls", "-la", "--color"}},
		{[]string{"--cwd", "/w", "sb1", "grep", "--cwd", "x"}, []string{"grep", "--cwd", "x"}},
		{[]string{"sb1", "--", "ls", "-la"}, []string{"ls", "-la"}},
		{[]string{"sb1", "--", "--", "x"}, []string{"--", "x"}},
		{[]string{"sb1", "git", "checkout", "--", "a.txt"}, []string{"git", "checkout", "--", "a.txt"}},
		{[]string{"sb1", "-h"}, []string{"-h"}},
	} {
		code, _, errOut := spProcess(t, env, append([]string{"exec"}, tc.args...)...)
		var req struct{ Cmd []string }
		if err := json.Unmarshal([]byte(a.body("POST /v1/sandboxes/sb1/exec")), &req); err != nil || code != 0 || !slices.Equal(req.Cmd, tc.want) {
			t.Errorf("%q: exit %d, ran %q, want %q; %s", tc.args, code, req.Cmd, tc.want, errOut)
		}
	}
	for want, args := range map[string][]string{
		"goes before the --": {"exec", "--", "sb1", "ls"},
		"usage: sp exec":     {"exec", "sb1"},
		"not both":           {"exec", "--shell", "ls", "sb1", "ls"},
	} {
		if code, _, errOut := spProcess(t, env, args...); code != 125 || !strings.Contains(errOut, want) {
			t.Errorf("%q: exit %d, %s", args, code, errOut)
		}
	}
}

// An exit code has to say whose failure it was, with --json too.
func TestExecExitCodes(t *testing.T) {
	a := startCLIApp(t)
	env := []string{"SAFEPIT_URL=" + a.URL, "SAFEPIT_API_KEY=" + a.APIKey}
	loginCLI(t, a)
	id := createCLI(t)
	if code, _, errOut := spProcess(t, env, "exec", "--shell", "mkdir d; echo not a program > f; printf '#!/bin/sh\necho ran' > s; chmod 755 s", id); code != 0 {
		t.Fatal(code, errOut)
	}
	for _, tc := range []struct {
		what string
		env  []string
		args []string
		code int
		says string
	}{
		{"its own", env, []string{id, "sh", "-c", "exit 7"}, 7, ""},
		{"its own 1", env, []string{id, "false"}, 1, ""},
		{"timeout", env, []string{"--timeout", "150ms", id, "sleep", "30"}, 124, "--timeout"},
		{"killed", env, []string{id, "sh", "-c", "kill -9 $$"}, 137, ""},
		{"terminated", env, []string{id, "sh", "-c", "kill $$"}, 143, ""},
		{"not found", env, []string{id, "no-such-program"}, 127, "no-such-program"},
		{"no such file", env, []string{id, "./nothing"}, 127, "nothing"},
		{"a flag after the id", env, []string{id, "--timeout", "5s", "ls"}, 127, "go before it"},
		{"a line in quotes", env, []string{id, "ls -la"}, 127, "--shell 'ls -la'"},
		{"not executable", env, []string{id, "./f"}, 126, "permission denied"},
		{"a folder", env, []string{id, "./d"}, 126, "permission denied"},
		{"no such cwd", env, []string{"--cwd", "/no/where", id, "ls"}, 125, "chdir"},
		{"no such sandbox", env, []string{"sbnone", "ls"}, 125, "sp ls"},
		{"no login", nil, []string{id, "ls"}, 125, "sp login"},
		{"no server", []string{"SAFEPIT_URL=http://127.0.0.1:1", "SAFEPIT_API_KEY=" + testKey}, []string{id, "ls"}, 125, "cannot reach"},
		{"bad flag value", env, []string{"--timeout", "30", id, "ls"}, 125, "30s"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			t.Parallel()
			code, _, errOut := spProcess(t, tc.env, append([]string{"exec"}, tc.args...)...)
			if code != tc.code || !strings.Contains(errOut, tc.says) {
				t.Errorf("exit %d, want %d with %q; %s", code, tc.code, tc.says, errOut)
			}
			if tc.what == "bad flag value" {
				return // before sp knows about --json
			}
			code, out, errOut := spProcess(t, tc.env, append([]string{"exec", "--json"}, tc.args...)...)
			var got map[string]any
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("--json: %v in %q; %s", err, out, errOut)
			}
			if code != tc.code || got["exit_code"] != float64(tc.code) || got["timed_out"] != (tc.code == 124) {
				t.Errorf("--json: exit %d, want %d; %s", code, tc.code, out)
			}
			for _, k := range []string{"exit_code", "stdout", "stderr", "duration_ms", "timed_out", "oom_killed", "oom_kills", "truncated", "error"} {
				if _, ok := got[k]; !ok {
					t.Errorf("--json: no %s in %s", k, out)
				}
			}
			if tc.code >= 124 && got["error"] == "" {
				t.Errorf("--json: no reason in %s", out)
			}
		})
	}
}

func TestExecJSONHasTheOutput(t *testing.T) {
	t.Parallel()
	_, env := answering(t, map[string]string{
		"POST /v1/sandboxes/sb1/exec": `200 {"exit_code":3,"stdout":"o\n","stderr":"e\n","duration_ms":12,"truncated":true}`,
		"POST /v1/sandboxes/sb2/exec": `200 {"exit_code":-1,"stdout":"","stderr":"","duration_ms":5,"oom_killed":true,"error":"signal: killed"}`,
	})
	code, out, errOut := spProcess(t, env, "exec", "--json", "sb1", "build")
	var got struct {
		ExitCode              int `json:"exit_code"`
		Stdout, Stderr, Error string
		DurationMs            int64 `json:"duration_ms"`
		Truncated             bool
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 3 || got.ExitCode != 3 || got.Stdout != "o\n" || got.Stderr != "e\n" || got.DurationMs != 12 || !got.Truncated || errOut != "" {
		t.Errorf("exit %d, %v, %s %s", code, err, out, errOut)
	}
	if code, out, _ := spProcess(t, env, "exec", "--json", "sb2", "build"); code != 137 || !strings.Contains(out, `"oom_killed": true`) || !strings.Contains(out, `"exit_code": 137`) {
		t.Errorf("out of memory: exit %d, %s", code, out)
	}
	for _, flag := range []string{"-t", "--background"} {
		if code, _, errOut := spProcess(t, env, "exec", "--json", flag, "sb1", "sh"); code != 125 || !strings.Contains(errOut, "--json goes with neither") {
			t.Errorf("with %s: exit %d, %s", flag, code, errOut)
		}
	}
}

func TestBackgroundExitCodes(t *testing.T) {
	a := startCLIApp(t)
	env := []string{"SAFEPIT_URL=" + a.URL, "SAFEPIT_API_KEY=" + a.APIKey}
	loginCLI(t, a)
	id := createCLI(t)
	if code, out, errOut := spProcess(t, env, "exec", "--background", id, "no-such-program"); code != 127 || out != "" {
		t.Errorf("not found: exit %d, %q %s", code, out, errOut)
	}
	if code, _, errOut := spProcess(t, env, "exec", "--background", "sbnone", "ls"); code != 125 {
		t.Errorf("no such sandbox: exit %d, %s", code, errOut)
	}
	if code, out, errOut := spProcess(t, env, "exec", "--background", id, "sh", "-c", "echo job says hi"); code != 0 || strings.TrimSpace(out) == "" {
		t.Errorf("a job: exit %d, %q %s", code, out, errOut)
	}
	if code, out, errOut := spProcess(t, env, "logs", "-f", id); code != 0 || out != "job says hi\n" {
		t.Errorf("sp logs: exit %d, %q %s", code, out, errOut)
	}
}

func TestUnknownCommand(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"delete": "sp rm", "kill": "sp rm", "stop": "sp rm", "list": "sp ls", "ps": "sp ls",
		"execute": "sp exec", "start": "sp create", "new": "sp create", "ssh": "sp shell",
		"crate": "sp create", "stauts": "sp status", "temlates": "sp templates", "xec": "sp exec", "snapshto": "sp snapshot",
		"DELETE": "sp rm", "zzzzzz": "", "frobnicate": "", "-x": "",
	} {
		code, out, errOut := spProcess(t, nil, name, "sb1")
		if code != 2 || out != "" || strings.Count(errOut, "\n") > 2 || !strings.Contains(errOut, "sp help") {
			t.Errorf("%s: exit %d, %q %q", name, code, out, errOut)
		}
		if want == "" && strings.Contains(errOut, "did you mean") || !strings.Contains(errOut, want) {
			t.Errorf("%s: want %q in %q", name, want, errOut)
		}
	}
}

func TestUnknownFlag(t *testing.T) {
	t.Parallel()
	for want, args := range map[string][]string{
		"--cwd":      {"exec", "--workdir", "/w", "sb1", "ls"},
		"--timeout":  {"exec", "--timeuot", "5s", "sb1", "ls"},
		"--template": {"create", "--templat", "base"},
		"--vcpus":    {"create", "--cpus", "2"},
		"--data-dir": {"key", "ls", "--datadir", "x"},
		"--listen":   {"server", "--lisen", ":1"},
		" -f?":       {"jobs", "logs", "--follow", "sb1"},
	} {
		code, _, errOut := spProcess(t, nil, args...)
		if code == 0 || strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, "did you mean") || !strings.Contains(errOut, want) {
			t.Errorf("%q: exit %d, want %q in one line: %q", args, code, want, errOut)
		}
	}
	if _, _, errOut := spProcess(t, nil, "ls", "--zzzzzz"); strings.Contains(errOut, "did you mean") {
		t.Errorf("a wild guess: %s", errOut)
	}
}

// Every command that sp help lists exists, and says how to use it.
func TestHelp(t *testing.T) {
	t.Parallel()
	code, out, errOut := spProcess(t, nil, "help")
	if code != 0 || errOut != "" || !strings.Contains(out, "sp help <command>") {
		t.Fatalf("exit %d, %q %q", code, out, errOut)
	}
	if strings.Index(out, "sp exec") > strings.Index(out, "sp server") {
		t.Error("the everyday commands don't come first")
	}
	seen := map[string]bool{}
	for line := range strings.Lines(out) {
		name, ok := strings.CutPrefix(line, "  sp ")
		if !ok {
			continue
		}
		name = strings.FieldsFunc(name, func(r rune) bool { return r == ' ' || r == '\n' || r == '|' })[0]
		if seen[name] || name == "version" {
			continue
		}
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if code, out, errOut := spProcess(t, nil, "help", name); code != 0 || !strings.Contains(strings.ToLower(out+errOut), "usage") {
				t.Errorf("exit %d, %q %q", code, out, errOut)
			}
		})
	}
	if len(seen) < 35 {
		t.Errorf("only %d commands: %v", len(seen), seen)
	}
	if code, _, errOut := spProcess(t, nil, "help", "jobs", "logs"); code != 0 || !strings.Contains(errOut, "sp jobs logs") {
		t.Errorf("help of a command of a group: exit %d, %q", code, errOut)
	}
	if code, _, errOut := spProcess(t, nil, "help", "delete"); code != 2 || !strings.Contains(errOut, "sp rm") {
		t.Errorf("help of an unknown one: exit %d, %q", code, errOut)
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	sandbox := func(state, more string) string {
		return fmt.Sprintf(`200 {"id":"sb1","template":"base","node_id":"n1","state":%q,"created_at":%q,"expires_at":%q,"size":{"vcpus":2,"memory_mib":1024,"disk_mib":4096}%s}`,
			state, now.Add(-time.Hour-time.Minute).Format(time.RFC3339), now.Add(90*time.Minute).Format(time.RFC3339), more)
	}
	_, env := answering(t, map[string]string{
		"GET /v1/sandboxes/sb1":       sandbox("running", ""),
		"GET /v1/sandboxes/sb1/procs": `200 [{"pid":41,"cmd":["npm","run","dev"],"running":true},{"pid":40,"cmd":["old"],"exit_code":1}]`,
	})
	code, out, errOut := spProcess(t, env, "status", "sb1")
	for _, want := range []string{"running", "base", "2 vCPUs, 1024 MiB of memory", "in 2h", "job 41", "npm run dev"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in %q", want, out)
		}
	}
	if code != 0 || errOut != "" || strings.Contains(out, "old") {
		t.Errorf("exit %d, %q %q", code, out, errOut)
	}
	code, out, _ = spProcess(t, env, "status", "--json", "sb1")
	var got struct {
		ID, State string
		Jobs      []struct{ PID int }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.ID != "sb1" || got.State != "running" || len(got.Jobs) != 1 || got.Jobs[0].PID != 41 {
		t.Errorf("--json: exit %d, %v, %s", code, err, out)
	}

	// Looking at a paused one must not wake it.
	a, env := answering(t, map[string]string{"GET /v1/sandboxes/sb1": sandbox("paused", `,"pause_reason":"user"`), "GET /v1/sandboxes/sb1/procs": "200 []"})
	code, out, _ = spProcess(t, env, "status", "sb1")
	if asked := a.asked("GET /v1/sandboxes/sb1/procs"); asked || code != 0 || !strings.Contains(out, "sp resume sb1") {
		t.Errorf("paused: exit %d, %s", code, out)
	}
	if code, _, errOut := spProcess(t, env, "status", "sb2"); code != 1 || !strings.Contains(errOut, "404") {
		t.Errorf("another: exit %d, %s", code, errOut)
	}
}

func TestPreview(t *testing.T) {
	t.Parallel()
	_, env := answering(t, map[string]string{"GET /v1/sandboxes/sb1/preview/3000": `200 {"url":"http://3000-sb1.safepit.example.test/"}`})
	if code, out, errOut := spProcess(t, env, "preview", "sb1", "3000"); code != 0 || out != "http://3000-sb1.safepit.example.test/\n" {
		t.Errorf("exit %d, %q %s", code, out, errOut)
	}
	code, out, _ := spProcess(t, env, "preview", "sb1", "3000", "--json")
	var got struct {
		ID   string
		Port int
		URL  string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.ID != "sb1" || got.Port != 3000 || got.URL == "" {
		t.Errorf("--json: exit %d, %v, %s", code, err, out)
	}
	for _, args := range [][]string{{"sb1"}, {"sb1", "http"}, {"sb1", "0"}, {"sb1", "70000"}, {"sb1", "1", "2"}} {
		if code, _, errOut := spProcess(t, env, append([]string{"preview"}, args...)...); code != 1 || !strings.Contains(errOut, "sp preview") {
			t.Errorf("%q: exit %d, %s", args, code, errOut)
		}
	}
}

const twoTemplates = `200 [{"id":"base","vcpus":1,"memory_mib":512,"default":true},{"id":"coding-agent","description":"Claude Code and others","vcpus":2,"memory_mib":2048,"disk_mib":8192},{"id":"docker","vcpus":2,"memory_mib":2048,"installed":false}]`

func TestTemplates(t *testing.T) {
	t.Parallel()
	_, env := answering(t, map[string]string{
		"GET /v1/templates":  twoTemplates,
		"POST /v1/sandboxes": `400 {"error":"unknown template \"python\"","code":"bad_request"}`,
	})
	code, out, errOut := spProcess(t, env, "templates")
	for _, want := range []string{"base", "(default)", "coding-agent", "Claude Code and others", "2048 MiB", "8192 MiB", "  (not installed)"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("exit %d, no %q in %q %s", code, want, out, errOut)
		}
	}
	code, out, _ = spProcess(t, env, "templates", "--json")
	var list []struct{ ID string }
	if err := json.Unmarshal([]byte(out), &list); err != nil || code != 0 || len(list) != 3 || list[1].ID != "coding-agent" {
		t.Errorf("--json: exit %d, %v, %s", code, err, out)
	}
	for _, cmd := range []string{"create", "code"} {
		if code, _, errOut := spProcess(t, env, cmd, "--template", "python"); code != 1 || !strings.Contains(errOut, `"python"`) || !strings.Contains(errOut, "base, coding-agent") || strings.Contains(errOut, "docker") {
			t.Errorf("%s: exit %d, %s", cmd, code, errOut)
		}
	}

	// A server that can't list them, and one that names them itself.
	_, env = answering(t, map[string]string{"POST /v1/sandboxes": `400 {"error":"unknown template \"python\""}`})
	if code, _, errOut := spProcess(t, env, "create", "--template", "python"); code != 1 || !strings.Contains(errOut, "/llms.txt") {
		t.Errorf("an older server: exit %d, %s", code, errOut)
	}
	if code, _, errOut := spProcess(t, env, "templates"); code != 1 || !strings.Contains(errOut, "older") {
		t.Errorf("an older server: exit %d, %s", code, errOut)
	}
	_, env = answering(t, map[string]string{
		"GET /v1/templates":  twoTemplates,
		"POST /v1/sandboxes": `400 {"error":"unknown template \"python\": want base or coding-agent"}`,
	})
	if _, _, errOut := spProcess(t, env, "create", "--template", "python"); strings.Count(errOut, "coding-agent") != 1 {
		t.Errorf("said twice: %s", errOut)
	}
}

func TestWhoami(t *testing.T) {
	t.Parallel()
	_, env := answering(t, map[string]string{"GET /v1/me": `200 {"owner_id":"dev","key_id":"key_1","key_name":"laptop","sandboxes":3,"version":"v9",
		"limits":{"egress":{"allow_domains":["pypi.org"]},"max_concurrent":5,"max_ttl_sec":3600}}`})
	code, out, errOut := spProcess(t, env, "whoami")
	for _, want := range []string{"http://127.0.0.1", "laptop", "pypi.org", "max-concurrent=5", "3", "v9"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("exit %d, no %q in %q %s", code, want, out, errOut)
		}
	}
	code, js, _ := spProcess(t, env, "whoami", "--json")
	var got struct {
		URL     string
		KeyName string `json:"key_name"`
		Limits  struct {
			MaxConcurrent int `json:"max_concurrent"`
		}
	}
	if err := json.Unmarshal([]byte(js), &got); err != nil || code != 0 || got.URL == "" || got.KeyName != "laptop" || got.Limits.MaxConcurrent != 5 {
		t.Errorf("--json: exit %d, %v, %s", code, err, js)
	}
	if strings.Contains(out+js, testKey) {
		t.Error("it prints the key")
	}
	_, env = answering(t, map[string]string{"GET /v1/me": `200 {"owner_id":"dev","key_id":"key_1","sandboxes":0,"version":"v9"}`})
	if code, out, _ := spProcess(t, env, "whoami"); code != 0 || !strings.Contains(out, "none") {
		t.Errorf("no limits: exit %d, %s", code, out)
	}
	_, env = answering(t, nil)
	if code, _, errOut := spProcess(t, env, "whoami"); code != 1 || !strings.Contains(errOut, "older") {
		t.Errorf("an older server: exit %d, %s", code, errOut)
	}
}

// Errors of the usual path end in what to do next.
func TestErrorsSayWhatToDo(t *testing.T) {
	t.Parallel()
	_, env := answering(t, map[string]string{
		"GET /v1/sandboxes/sbgone":            `410 {"error":"sandbox sbgone was lost: its node restarted without it"}`,
		"GET /v1/sandboxes/sbnone":            `404 {"error":"sandbox not found"}`,
		"POST /v1/sandboxes":                  `429 {"error":"too many sandboxes","code":"quota_exceeded"}`,
		"GET /v1/sandboxes/sbdeny":            `403 {"error":"no"}`,
		"GET /v1/sandboxes/sbpaus/preview/80": `409 {"error":"paused","code":"sandbox_paused"}`,
	})
	for want, args := range map[string][]string{
		"sp create": {"status", "sbgone"},
		"sp ls":     {"status", "sbnone"},
		"sp rm":     {"create"},
		"sp whoami": {"status", "sbdeny"},
		"sp resume": {"preview", "sbpaus", "80"},
	} {
		if code, _, errOut := spProcess(t, env, args...); code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("%q: exit %d, no %q in %s", args, code, want, errOut)
		}
	}
	if code, _, errOut := spProcess(t, []string{"SAFEPIT_API_KEY=" + testKey}, "ls", "--url", "http://127.0.0.1:1"); code != 1 || strings.Contains(errOut, "sp connect") {
		t.Errorf("a server was named: exit %d, %s", code, errOut)
	}
}

// `sp run <id> <cmd>` would run the command here, outside of the sandbox.
func TestRunRefusesASandboxID(t *testing.T) {
	t.Parallel()
	code, out, errOut := spProcess(t, nil, "run", "sbogxun5daad4rcird", "echo", "hi")
	if code == 0 || out != "" || !strings.Contains(errOut, "sp exec sbogxun5daad4rcird") {
		t.Errorf("exit %d, %q %s", code, out, errOut)
	}
}

// The docs that agents read have every command, and the list of llms.txt has
// each once: merges have doubled its lines before.
func TestDocsHaveEveryCommand(t *testing.T) {
	t.Parallel()
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cli, llms := read("../../docs/CLI.md"), read("../../llms.txt")
	for _, name := range commandNames() {
		if !strings.Contains(cli, "`sp "+name) {
			t.Errorf("docs/CLI.md has no sp %s", name)
		}
		if !strings.Contains(llms, "sp "+name) {
			t.Errorf("llms.txt has no sp %s", name)
		}
	}
	seen := map[string]bool{}
	for line := range strings.Lines(llms) {
		what, _, _ := strings.Cut(line, "[")
		if !strings.HasPrefix(what, "- ") || strings.HasPrefix(what, "- [") || what == "- " {
			continue
		}
		if name, _, ok := strings.Cut(what, ":"); ok {
			what = name
		}
		if seen[what] {
			t.Errorf("llms.txt has two lines about %q", what)
		}
		seen[what] = true
	}
}

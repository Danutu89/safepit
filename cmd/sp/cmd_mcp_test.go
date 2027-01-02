package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// Every test here has a home of its own: the real configuration of the agents
// on this machine must not be touched.

const mcpRefused = `405 {"error":"this MCP server takes only POST"}`

// mcpHome returns a home and the environment of an sp whose server has MCP.
func mcpHome(t *testing.T) (home string, a *answers, env []string) {
	t.Helper()
	a, env = answering(t, map[string]string{
		"GET /mcp":                         mcpRefused,
		"GET /mcp/sb1":                     mcpRefused,
		"POST /v1/sandboxes/sb1/mcp-token": `201 {"id":"key_9","token":"sp_token_of_sb1","sandbox_id":"sb1"}`,
	})
	home = t.TempDir()
	return home, a, append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, "conf"))
}

// mcpConfigDir is the os.UserConfigDir of a process with mcpHome's environment:
// macOS doesn't read XDG_CONFIG_HOME.
func mcpConfigDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support")
	}
	return filepath.Join(home, "conf")
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func serverURL(env []string) string { return strings.TrimPrefix(env[0], "SAFEPIT_URL=") }

func TestMCPInstall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent, file, old string
		want             func(url string) string
	}{
		{"claude", ".claude.json", "", func(url string) string {
			return `{
  "mcpServers": {
    "safepit": {
      "type": "http",
      "url": "` + url + `/mcp",
      "headers": {
        "Authorization": "Bearer ${SAFEPIT_API_KEY}"
      }
    }
  }
}
`
		}},
		// What it has stays byte for byte, large numbers and odd spaces too.
		{"claude", ".claude.json", `{
  "big": 12345678901234567890.10,   "html": "<a&b>",
  "mcpServers": {
    "other": {"command": "x"}
  },
  "last":[ 1,2 ]
}`, func(url string) string {
			return `{
  "big": 12345678901234567890.10,   "html": "<a&b>",
  "mcpServers": {
    "other": {"command": "x"},
    "safepit": {
      "type": "http",
      "url": "` + url + `/mcp",
      "headers": {
        "Authorization": "Bearer ${SAFEPIT_API_KEY}"
      }
    }
  },
  "last":[ 1,2 ]
}`
		}},
		// An older entry is brought up to date, and keeps what the user added.
		{"cursor", ".cursor/mcp.json", "{\n\t\"mcpServers\": {\n\t\t\"safepit\": {\"url\": \"http://old/mcp\", \"mine\": true}\n\t}\n}\n", func(url string) string {
			return "{\n\t\"mcpServers\": {\n\t\t\"safepit\": {\"url\": \"" + url + "/mcp\", \"mine\": true,\"headers\":{\"Authorization\":\"Bearer ${env:SAFEPIT_API_KEY}\"}}\n\t}\n}\n"
		}},
		{"codex", ".codex/config.toml", "# mine\nmodel = \"x\" # why\n\n[mcp_servers.other]\ncommand = \"y\"\n", func(url string) string {
			return "# mine\nmodel = \"x\" # why\n\n[mcp_servers.other]\ncommand = \"y\"\n\n[mcp_servers.safepit]\nurl = \"" + url + "/mcp\"\nbearer_token_env_var = \"SAFEPIT_API_KEY\"\n"
		}},
		{"codex", ".codex/config.toml", "[mcp_servers.safepit] # ours\nenabled = true\nurl = \"http://old/mcp\"\n[tui]\nurl = \"keep\"\n", func(url string) string {
			return "[mcp_servers.safepit] # ours\nbearer_token_env_var = \"SAFEPIT_API_KEY\"\nenabled = true\nurl = \"" + url + "/mcp\"\n[tui]\nurl = \"keep\"\n"
		}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			t.Parallel()
			home, _, env := mcpHome(t)
			path := filepath.Join(home, tc.file)
			mode := os.FileMode(0o600)
			if tc.old != "" {
				mode = 0o640
				writeFile(t, path, tc.old, mode)
			}
			code, out, errOut := spProcess(t, env, "mcp", "install", tc.agent)
			if code != 0 || !strings.Contains(out, "SAFEPIT_API_KEY") || !strings.Contains(out, path) {
				t.Fatalf("exit %d, %q %s", code, out, errOut)
			}
			if got, want := readFile(t, path), tc.want(serverURL(env)); got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
			if st, err := os.Stat(path); err != nil || st.Mode().Perm() != mode {
				t.Errorf("mode %v, want %v (%v)", st.Mode(), mode, err)
			}
			before := readFile(t, path)
			code, again, errOut := spProcess(t, env, "mcp", "install", tc.agent)
			if code != 0 || !strings.Contains(again, "up to date") || readFile(t, path) != before {
				t.Errorf("again: exit %d, %q %s", code, again, errOut)
			}
			for what, s := range map[string]string{"output": out + errOut + again, "file": before} {
				if strings.Contains(s, testKey) {
					t.Errorf("the key is in the %s", what)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*.sp-*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// A key that only sp knows goes into a file of the user's, and the output says
// where, not what.
func TestMCPInstallWithASavedLogin(t *testing.T) {
	t.Parallel()
	home, _, env := mcpHome(t)
	conf := filepath.Join(mcpConfigDir(home), "safepit")
	writeFile(t, filepath.Join(conf, "config.json"), `{"url":"`+serverURL(env)+`","api_key":"`+testKey+`"}`, 0o600)
	env = append(env, "SAFEPIT_URL=", "SAFEPIT_API_KEY=")
	code, out, errOut := spProcess(t, env, "mcp", "install", "claude")
	file := filepath.Join(conf, "mcp", "SAFEPIT_API_KEY")
	if code != 0 || strings.Contains(out+errOut, testKey) || !strings.Contains(out, `SAFEPIT_API_KEY="$(cat '`+file+`')" claude`) && !strings.Contains(out, `SAFEPIT_API_KEY="$(cat `+file+`)" claude`) {
		t.Fatalf("exit %d, %q %s", code, out, errOut)
	}
	if got := readFile(t, file); got != testKey+"\n" {
		t.Errorf("the file has %q", got)
	}
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v (%v)", st.Mode(), err)
	}
	if strings.Contains(readFile(t, filepath.Join(home, ".claude.json")), testKey) {
		t.Error("the key is in the configuration of claude")
	}
}

func TestMCPInstallForOneSandbox(t *testing.T) {
	t.Parallel()
	home, a, env := mcpHome(t)
	const tokens = "POST /v1/sandboxes/sb1/mcp-token"
	code, out, errOut := spProcess(t, env, "mcp", "install", "codex", "--sandbox", "sb1")
	if code != 0 || strings.Contains(out+errOut, "sp_token_of_sb1") || strings.Contains(out+errOut, testKey) {
		t.Fatalf("exit %d, %q %s", code, out, errOut)
	}
	file := filepath.Join(mcpConfigDir(home), "safepit", "mcp", "SAFEPIT_MCP_TOKEN_SB1")
	if got := readFile(t, file); got != "sp_token_of_sb1\n" || !strings.Contains(out, file) {
		t.Errorf("the token file has %q; %s", got, out)
	}
	config := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if want := "[mcp_servers.safepit-sb1]\nurl = \"" + serverURL(env) + "/mcp/sb1\"\nbearer_token_env_var = \"SAFEPIT_MCP_TOKEN_SB1\"\n"; config != want {
		t.Errorf("got\n%s\nwant\n%s", config, want)
	}

	// The token that works is kept; one that doesn't is replaced.
	forget := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.got, tokens)
	}
	forget()
	if code, out, errOut := spProcess(t, env, "mcp", "install", "codex", "--sandbox", "sb1"); code != 0 || a.asked(tokens) || !strings.Contains(out, "up to date") {
		t.Errorf("again: exit %d, another token: %v, %q %s", code, a.asked(tokens), out, errOut)
	}
	a.mu.Lock()
	a.have["GET /mcp/sb1"] = `401 {"error":"invalid api key"}`
	a.mu.Unlock()
	if code, _, errOut := spProcess(t, env, "mcp", "install", "codex", "--sandbox", "sb1"); code != 0 || !a.asked(tokens) {
		t.Errorf("a token that ended: exit %d, another token: %v, %s", code, a.asked(tokens), errOut)
	}
	if code, _, errOut := spProcess(t, env, "mcp", "install", "codex", "--sandbox", "sbnone"); code != 1 || !strings.Contains(errOut, "404") {
		t.Errorf("no such sandbox: exit %d, %s", code, errOut)
	}
}

func TestMCPInstallPrints(t *testing.T) {
	t.Parallel()
	for agent, want := range map[string]string{
		"claude": `"Authorization": "Bearer ${SAFEPIT_MCP_TOKEN_SB1}"`,
		"cursor": `"Authorization": "Bearer ${env:SAFEPIT_MCP_TOKEN_SB1}"`,
		"codex":  `bearer_token_env_var = "SAFEPIT_MCP_TOKEN_SB1"`,
	} {
		home, a, env := mcpHome(t)
		code, out, errOut := spProcess(t, env, "mcp", "install", "--print", "--sandbox", "sb1", agent)
		if code != 0 || !strings.Contains(out, want) || !strings.Contains(out, "/mcp/sb1") || strings.Contains(out+errOut, testKey) {
			t.Errorf("%s: exit %d, %s %s", agent, code, out, errOut)
		}
		if left, _ := os.ReadDir(home); len(left) > 0 || len(a.got) > 0 {
			t.Errorf("%s: wrote %v, asked %v", agent, left, a.got)
		}
	}
}

func TestMCPInstallInAProject(t *testing.T) {
	t.Parallel()
	for agent, file := range map[string]string{"claude": ".mcp.json", "cursor": ".cursor/mcp.json", "codex": ".codex/config.toml"} {
		home, _, env := mcpHome(t)
		dir := t.TempDir()
		if code, out, errOut := spProcess(t, env, "mcp", "install", agent, "--dir", dir); code != 0 || !strings.Contains(out, filepath.Join(dir, file)) {
			t.Errorf("%s: exit %d, %q %s", agent, code, out, errOut)
		}
		if got := readFile(t, filepath.Join(dir, file)); !strings.Contains(got, "/mcp") || strings.Contains(got, testKey) {
			t.Errorf("%s: %s", agent, got)
		}
		if left, _ := os.ReadDir(home); len(left) > 0 {
			t.Errorf("%s: also wrote %v in the home", agent, left)
		}
	}
	_, _, env := mcpHome(t)
	if code, _, errOut := spProcess(t, env, "mcp", "install", "claude", "--dir", "/no/such/dir"); code != 1 || !strings.Contains(errOut, "--dir") {
		t.Errorf("no such folder: exit %d, %s", code, errOut)
	}
}

// Agents move their folder with a variable, and users keep their dotfiles
// behind links.
func TestMCPInstallFollowsVariablesAndLinks(t *testing.T) {
	t.Parallel()
	home, _, env := mcpHome(t)
	for agent, v := range map[string][2]string{"claude": {"CLAUDE_CONFIG_DIR", ".claude.json"}, "codex": {"CODEX_HOME", "config.toml"}} {
		dir := t.TempDir()
		if code, _, errOut := spProcess(t, append(env, v[0]+"="+dir), "mcp", "install", agent); code != 0 {
			t.Fatalf("%s: exit %d, %s", agent, code, errOut)
		}
		readFile(t, filepath.Join(dir, v[1]))
	}
	real := filepath.Join(home, "dotfiles", "mcp.json")
	writeFile(t, real, "{}", 0o644)
	link := filepath.Join(home, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../dotfiles/mcp.json", link); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := spProcess(t, env, "mcp", "install", "cursor"); code != 0 {
		t.Fatalf("exit %d, %s", code, errOut)
	}
	if to, err := os.Readlink(link); err != nil || to != "../dotfiles/mcp.json" || !strings.Contains(readFile(t, real), "safepit") {
		t.Errorf("the link is now %q (%v), and its file has %s", to, err, readFile(t, real))
	}
	if err := os.Remove(real); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := spProcess(t, env, "mcp", "install", "cursor"); code != 1 || !strings.Contains(errOut, "doesn't exist") {
		t.Errorf("a link to nothing: exit %d, %s", code, errOut)
	}
}

// A file that can't be read, or changed safely, stays as it is, and no token is
// made for it.
func TestMCPInstallRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ agent, file, old string }{
		{"claude", ".claude.json", `{"mcpServers": {`},
		{"claude", ".claude.json", `[]`},
		{"claude", ".claude.json", `null`},
		{"claude", ".claude.json", `{"mcpServers": []}`},
		{"cursor", ".cursor/mcp.json", "{\n  // a comment\n}"},
		{"cursor", ".cursor/mcp.json", `{} {}`},
		{"codex", ".codex/config.toml", "model = \n"},
		{"codex", ".codex/config.toml", "mcp_servers = 3\n"},
		{"codex", ".codex/config.toml", "mcp_servers = { other = { command = \"x\" } }\n"},
	} {
		home, a, env := mcpHome(t)
		path := filepath.Join(home, tc.file)
		writeFile(t, path, tc.old, 0o644)
		code, out, errOut := spProcess(t, env, "mcp", "install", "--sandbox", "sb1", tc.agent)
		if code != 1 || out != "" || !strings.Contains(errOut, path) || !strings.Contains(errOut, "not changed") {
			t.Errorf("%q: exit %d, %q %s", tc.old, code, out, errOut)
		}
		if got := readFile(t, path); got != tc.old || len(a.got) > 0 {
			t.Errorf("%q: now %q, asked %v", tc.old, got, a.got)
		}
	}
}

func TestMCPInstallRefusals(t *testing.T) {
	t.Parallel()
	home, _, env := mcpHome(t)
	for want, args := range map[string][]string{
		"claude, codex, cursor, gemini, opencode or vscode": {"vim"},
		"usage: sp mcp install":                             {},
		"not a sandbox id":                                  {"claude", "--sandbox", "../x"},
	} {
		if code, _, errOut := spProcess(t, env, append([]string{"mcp", "install"}, args...)...); code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("%q: exit %d, %s", args, code, errOut)
		}
	}
	// Through SSH the URL leads nowhere for anybody but sp.
	writeFile(t, filepath.Join(mcpConfigDir(home), "safepit", "config.json"), `{"url":"http://localhost:8080","api_key":"`+testKey+`","ssh":"me@server.test"}`, 0o600)
	saved := append(env, "SAFEPIT_URL=", "SAFEPIT_API_KEY=")
	for _, args := range [][]string{{"claude"}, {"claude", "--print"}} {
		code, out, errOut := spProcess(t, saved, append([]string{"mcp", "install"}, args...)...)
		if code != 1 || out != "" || !strings.Contains(errOut, "me@server.test") || !strings.Contains(errOut, "a URL that answers") {
			t.Errorf("%q over SSH: exit %d, %q %s", args, code, out, errOut)
		}
	}
	// A key that doesn't work is not worth writing down.
	_, bad := answering(t, map[string]string{"GET /mcp": `401 {"error":"invalid api key"}`})
	if code, _, errOut := spProcess(t, append(bad, "HOME="+home), "mcp", "install", "claude"); code != 1 || !strings.Contains(errOut, "401") {
		t.Errorf("a bad key: exit %d, %s", code, errOut)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude.json")); err == nil {
		t.Error("something was written")
	}
}

// Whatever the file had, all of it is still there, and doing it again changes
// nothing.
func FuzzEditMCPJSON(f *testing.F) {
	for _, s := range []string{"", "{}", " {\n}\n", `{"a":1}`, "{\n    \"a\": [1, {}]\n}", `{"mcpServers":{}}`, `{"mcpServers":{"safepit":{}}}`,
		`{"mcpServers":{"safepit":{"headers":{"X":"y"}}},"mcpServers":{"o":1}}`, `{"mcpServers":{"safepit":{"url":7,"type":null}}}`, "{\r\n\t\"é\\\"\": \"}\"\r\n}"} {
		f.Add(s)
	}
	srv := mcpServer{name: "safepit", url: "http://h/mcp", keyVar: "V"}
	edit := mcpAgents["claude"].edit
	f.Fuzz(func(t *testing.T, old string) {
		got, err := edit([]byte(old), srv)
		if err != nil {
			return
		}
		var before, after map[string]any
		if json.Unmarshal([]byte(old), &before) != nil {
			before = nil
		}
		if err := json.Unmarshal(got, &after); err != nil {
			t.Fatalf("%q became %q: %v", old, got, err)
		}
		entry := func(doc map[string]any) map[string]any {
			servers, _ := doc["mcpServers"].(map[string]any)
			e, _ := servers["safepit"].(map[string]any)
			return e
		}
		e := entry(after)
		if h, _ := e["headers"].(map[string]any); e["type"] != "http" || e["url"] != srv.url || h["Authorization"] != "Bearer ${V}" {
			t.Fatalf("%q became %q", old, got)
		}
		// Without what sp set, the two are the same.
		for _, doc := range []map[string]any{before, after} {
			if e := entry(doc); e != nil {
				delete(e, "type")
				delete(e, "url")
				if h, ok := e["headers"].(map[string]any); ok {
					delete(h, "Authorization")
					if len(h) == 0 {
						delete(e, "headers")
					}
				}
				if len(e) == 0 {
					delete(doc["mcpServers"].(map[string]any), "safepit")
				}
			}
			if s, ok := doc["mcpServers"].(map[string]any); ok && len(s) == 0 {
				delete(doc, "mcpServers")
			}
		}
		if len(before)+len(after) > 0 && !reflect.DeepEqual(before, after) {
			t.Fatalf("%q became %q", old, got)
		}
		if again, err := edit(got, srv); err != nil || !bytes.Equal(again, got) {
			t.Fatalf("%q, then %q: %v", got, again, err)
		}
	})
}

func FuzzEditCodexTOML(f *testing.F) {
	for _, s := range []string{"", "a = 1", "[mcp_servers]\n", "[mcp_servers.safepit]", "[mcp_servers.safepit]\nurl = \"x\"\r\n", "[ mcp_servers . \"safepit\" ]\nurl='''\n[x]\n'''\n",
		"[mcp_servers.safepit.env]\nA = \"b\"\n", "s = \"\"\"\n[mcp_servers.safepit]\n\"\"\"\n", "mcp_servers.safepit.url = \"x\"\n", "[[a]]\n[[a]]\nb = 2020-01-01\n"} {
		f.Add(s)
	}
	srv := mcpServer{name: "safepit", url: "http://h/mcp", keyVar: "V"}
	f.Fuzz(func(t *testing.T, old string) {
		got, err := editCodexTOML([]byte(old), srv)
		if err != nil {
			return
		}
		var doc map[string]any // not a struct: that matches names in any case
		if err := toml.Unmarshal(got, &doc); err != nil {
			t.Fatalf("%q became %q: %v", old, got, err)
		}
		servers, _ := doc["mcp_servers"].(map[string]any)
		if e, _ := servers["safepit"].(map[string]any); e["url"] != srv.url || e["bearer_token_env_var"] != srv.keyVar {
			t.Fatalf("%q became %q", old, got)
		}
		if again, err := editCodexTOML(got, srv); err != nil || !bytes.Equal(again, got) {
			t.Fatalf("%q, then %q: %v", got, again, err)
		}
	})
}

// An agent that gets the server also learns to use sp, which has more than the
// server: once, and not for a single sandbox, whose token opens nothing else.
func TestMCPInstallTeachesTheAgent(t *testing.T) {
	t.Parallel()
	for agent, folder := range map[string]string{"claude": ".claude", "codex": ".agents", "cursor": ".agents"} {
		home, _, env := mcpHome(t)
		file := filepath.Join(home, folder, "skills", "safepit", "SKILL.md")
		for _, args := range [][]string{{"--no-skills"}, {"--print"}, {"--sandbox", "sb1"}} {
			if code, _, errOut := spProcess(t, env, append([]string{"mcp", "install", agent}, args...)...); code != 0 {
				t.Fatalf("%s %v: exit %d, %s", agent, args, code, errOut)
			}
			if _, err := os.Stat(file); err == nil {
				t.Fatalf("%s %v: installed the skill", agent, args)
			}
		}
		code, _, errOut := spProcess(t, env, "mcp", "install", agent)
		if code != 0 || !strings.Contains(errOut, file) || readFile(t, file) != theSkill {
			t.Errorf("%s: exit %d, %s", agent, code, errOut)
		}
		writeFile(t, file, "mine\n", 0o644)
		code, _, errOut = spProcess(t, env, "mcp", "install", agent)
		if code != 0 || !strings.Contains(errOut, "kept: "+file) || readFile(t, file) != "mine\n" {
			t.Errorf("%s, with a skill that was changed: exit %d, %s", agent, code, errOut)
		}

		dir := t.TempDir()
		if code, _, errOut := spProcess(t, env, "mcp", "install", agent, "--dir", dir); code != 0 {
			t.Fatalf("%s: exit %d, %s", agent, code, errOut)
		}
		if got := readFile(t, filepath.Join(dir, folder, "skills", "safepit", "SKILL.md")); got != theSkill {
			t.Errorf("%s: the skill of the project is %q", agent, got)
		}
	}

	home, _, env := mcpHome(t)
	moved := t.TempDir()
	if code, _, errOut := spProcess(t, append(env, "CLAUDE_CONFIG_DIR="+moved), "mcp", "install", "claude"); code != 0 {
		t.Fatalf("exit %d, %s", code, errOut)
	}
	readFile(t, filepath.Join(moved, "skills", "safepit", "SKILL.md"))

	// The server is there also when the skill can't be.
	writeFile(t, filepath.Join(home, ".agents"), "a file", 0o644)
	code, out, errOut := spProcess(t, env, "mcp", "install", "codex")
	if code != 0 || !strings.Contains(out, "added the MCP server") || !strings.Contains(errOut, "warning: the skill was not installed") {
		t.Errorf("no place for the skill: exit %d, %q %s", code, out, errOut)
	}
}

// The agents whose files may have comments: each stays, beside what it is about.
func TestMCPInstallKeepsComments(t *testing.T) {
	t.Parallel()
	vscode := func(home string) string { return filepath.Join(mcpConfigDir(home), "Code", "User", "mcp.json") }
	opencode := func(name string) func(string) string {
		return func(home string) string { return filepath.Join(home, "conf", "opencode", name) }
	}
	gemini := func(home string) string { return filepath.Join(home, ".gemini", "settings.json") }
	headers := func(in, auth string) string {
		return in + `"headers": {` + in + `  "Authorization": "` + auth + `"` + in + `}`
	}
	remote := func(in, url, file string) string {
		return `{` + in + `"type": "remote",` + in + `"url": "` + url + `/mcp",` + in + `"oauth": false,` + headers(in, "Bearer {file:"+file+"}")
	}
	for name, tc := range map[string]struct {
		agent     string
		file      func(home string) string
		old, want string
	}{
		"vscode": {"vscode", vscode, "", "{\n  \"servers\": {\n    \"safepit\": {\n      \"type\": \"http\",\n      \"url\": \"URL/mcp\"," +
			headers("\n      ", "Bearer ${env:SAFEPIT_API_KEY}") + "\n    }\n  }\n}\n"},
		"vscode with comments": {"vscode", vscode,
			"// mine\n{\n\t\"servers\": {\n\t\t// the other\n\t\t\"other\": {\"url\": \"http://x//y\"}, // why, \"so\"\n\t},\n\t/* none */ \"inputs\": [],\n}\n",
			"// mine\n{\n\t\"servers\": {\n\t\t// the other\n\t\t\"other\": {\"url\": \"http://x//y\"}, // why, \"so\"\n\t\t\"safepit\": {\n\t\t\t\"type\": \"http\",\n\t\t\t\"url\": \"URL/mcp\"," +
				"\n\t\t\t\"headers\": {\n\t\t\t\t\"Authorization\": \"Bearer ${env:SAFEPIT_API_KEY}\"\n\t\t\t}\n\t\t}\n\t},\n\t/* none */ \"inputs\": [],\n}\n"},
		"opencode": {"opencode", opencode("opencode.json"), "", "{\n  \"mcp\": {\n    \"safepit\": " + remote("\n      ", "URL", "FILE") + "\n    }\n  }\n}\n"},
		"opencode, comments alone": {"opencode", opencode("opencode.jsonc"), "// nothing yet",
			"// nothing yet\n{\n  \"mcp\": {\n    \"safepit\": " + remote("\n      ", "URL", "FILE") + "\n    }\n  }\n}\n"},
		"opencode, an object with a comment": {"opencode", opencode("opencode.jsonc"), "{\n  // nothing yet\n}\n",
			"{\n  \"mcp\": {\n    \"safepit\": " + remote("\n      ", "URL", "FILE") + "\n    }\n  }\n  // nothing yet\n}\n"},
		"opencode 2": {"opencode", opencode("opencode.jsonc"), "{\n  \"mcp\": {\n    \"servers\": {\n      \"a\": {\"type\": \"local\"} // mine\n    }\n  }\n}\n",
			"{\n  \"mcp\": {\n    \"servers\": {\n      \"a\": {\"type\": \"local\"}, // mine\n      \"safepit\": " + remote("\n        ", "URL", "FILE") + "\n      }\n    }\n  }\n}\n"},
		"opencode, a server called servers": {"opencode", opencode("opencode.json"), "{\n  \"mcp\": {\n    \"servers\": {\"type\": \"local\"}\n  }\n}\n",
			"{\n  \"mcp\": {\n    \"servers\": {\"type\": \"local\"},\n    \"safepit\": " + remote("\n      ", "URL", "FILE") + "\n    }\n  }\n}\n"},
		"gemini": {"gemini", gemini, "{\"theme\":\"x\"}",
			"{\"theme\":\"x\",\"mcpServers\":{\"safepit\":{\"type\":\"http\",\"url\":\"URL/mcp\",\"headers\":{\"Authorization\":\"Bearer ${SAFEPIT_API_KEY}\"}}}}"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, _, env := mcpHome(t)
			path := tc.file(home)
			if tc.old != "" {
				writeFile(t, path, tc.old, 0o600)
			}
			keyFile := filepath.Join(mcpConfigDir(home), "safepit", "mcp", "SAFEPIT_API_KEY")
			code, out, errOut := spProcess(t, env, "mcp", "install", tc.agent)
			if code != 0 || !strings.Contains(out, path) {
				t.Fatalf("exit %d, %q %s", code, out, errOut)
			}
			want := strings.NewReplacer("URL", serverURL(env), "FILE", keyFile).Replace(tc.want)
			got := readFile(t, path)
			if got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
			if code, again, errOut := spProcess(t, env, "mcp", "install", tc.agent); code != 0 || !strings.Contains(again, "up to date") || readFile(t, path) != got {
				t.Errorf("again: exit %d, %q %s", code, again, errOut)
			}
			if strings.Contains(got+out+errOut, testKey) {
				t.Error("the key is in the file or the output")
			}
			// Only the one that reads the file gets a copy of a key that is in the shell.
			if _, err := os.Stat(keyFile); (err == nil) != (tc.agent == "opencode") {
				t.Errorf("the file with the key: %v", err)
			}
			if tc.agent == "opencode" && readFile(t, keyFile) != testKey+"\n" {
				t.Error("the file has another key")
			}
		})
	}
}

// The files of a project, and the file of OpenCode that is there.
func TestMCPInstallIntoAProject(t *testing.T) {
	t.Parallel()
	_, _, env := mcpHome(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "opencode.jsonc"), "{}", 0o644)
	for agent, file := range map[string]string{"vscode": ".vscode/mcp.json", "opencode": "opencode.jsonc", "gemini": ".gemini/settings.json"} {
		if code, _, errOut := spProcess(t, env, "mcp", "install", agent, "--dir", dir); code != 0 {
			t.Fatalf("%s: exit %d, %s", agent, code, errOut)
		}
		if got := readFile(t, filepath.Join(dir, file)); !strings.Contains(got, "/mcp\"") {
			t.Errorf("%s: %s", agent, got)
		}
	}
	if exists(filepath.Join(dir, "opencode.json")) {
		t.Error("opencode has two files now")
	}
}

// The key of a variable that is set for one command alone has to outlive it.
func TestMCPInstallSavesTheKey(t *testing.T) {
	t.Parallel()
	home, _, env := mcpHome(t)
	code, out, errOut := spProcess(t, env, "mcp", "install", "claude", "--save-key")
	file := filepath.Join(mcpConfigDir(home), "safepit", "mcp", "SAFEPIT_API_KEY")
	if code != 0 || !strings.Contains(out, file) || strings.Contains(out+errOut, testKey) {
		t.Fatalf("exit %d, %q %s", code, out, errOut)
	}
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 || readFile(t, file) != testKey+"\n" {
		t.Errorf("the file: %v", err)
	}
}

// What is left without its comments is JSON, at the same places.
func FuzzEditWithComments(f *testing.F) {
	for _, s := range []string{"", "//", "/*", "{}", "{/**/}", "{//\n}", "{\"a\":1,}", "{\"a\":1//,\n,}", "{\"a\":[1,2,],/*,*/\"b\":{},}//x", `{"a":"//\\"/*"}`,
		"{\"servers\":{\"safepit\":{\"headers\":{},},//\n},}", "{\"servers\":{/*a*/}}", "{\"a\":1/*b*/}"} {
		f.Add(s)
	}
	srv := mcpServer{name: "safepit", url: "http://h/mcp", keyVar: "V"}
	edit := mcpAgents["vscode"].edit
	f.Fuzz(func(t *testing.T, old string) {
		plain := blankComments([]byte(old), true)
		if len(plain) != len(old) {
			t.Fatalf("%q became %q", old, plain)
		}
		got, err := edit([]byte(old), srv)
		if err != nil {
			return
		}
		var before, after map[string]any
		json.Unmarshal(plain, &before)
		if err := json.Unmarshal(blankComments(got, true), &after); err != nil {
			t.Fatalf("%q became %q: %v", old, got, err)
		}
		servers, _ := after["servers"].(map[string]any)
		if e, _ := servers["safepit"].(map[string]any); e["url"] != srv.url || e["type"] != "http" {
			t.Fatalf("%q became %q", old, got)
		}
		delete(before, "servers")
		delete(after, "servers")
		if len(before)+len(after) > 0 && !reflect.DeepEqual(before, after) {
			t.Fatalf("%q became %q", old, got)
		}
		// No comment is lost: all that there was is still there, in its order.
		if left := got; !strings.Contains(old, "safepit") && !strings.Contains(old, `\u`) {
			for _, word := range strings.Fields(old) {
				for _, c := range []byte(word) {
					i := bytes.IndexByte(left, c)
					if i < 0 {
						t.Fatalf("%q became %q", old, got)
					}
					left = left[i+1:]
				}
			}
		}
		if again, err := edit(got, srv); err != nil || !bytes.Equal(again, got) {
			t.Fatalf("%q, then %q: %v", got, again, err)
		}
	})
}

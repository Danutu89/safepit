//go:build linux || darwin

package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The web app shows these words too, so that what is pasted there is the same.
const (
	wantCheckPrompt = "Check that the Safepit MCP server works. Use only its tools: create_sandbox, then exec `echo safepit-ok` in it, write_file /tmp/safepit-check.txt with the text ok and read_file it back, then stop_sandbox to delete it. Say for each step whether it passed, and stop at the first one that fails."
	wantCheckOfSb1  = "Check that the Safepit MCP server works in the sandbox sb1. Use only its tools: exec `echo safepit-ok`, write_file /tmp/safepit-check.txt with the text ok and read_file it back. Say for each step whether it passed, and stop at the first one that fails."
)

func TestMCPCheckPrintsThePrompt(t *testing.T) {
	t.Parallel()
	_, a, env := mcpHome(t)
	env = append(env, "PATH="+t.TempDir())
	for _, tc := range []struct {
		args      []string
		out, said string
	}{
		{[]string{"claude", "--print"}, wantCheckPrompt, ""},
		{[]string{"--print", "--sandbox", "sb1", "codex"}, wantCheckOfSb1, ""},
		{[]string{"cursor"}, wantCheckPrompt, "can't ask cursor by itself"},
		{[]string{"vscode", "--sandbox", "sb1"}, wantCheckOfSb1, "can't ask vscode by itself"},
		{[]string{"gemini"}, wantCheckPrompt, "gemini is not installed here"},
		{[]string{"claude", "--sandbox", "sb1"}, wantCheckOfSb1, "run sp mcp check claude --sandbox sb1,"},
	} {
		code, out, errOut := spProcess(t, env, append([]string{"mcp", "check"}, tc.args...)...)
		if code != 0 || out != tc.out+"\n" || !strings.Contains(errOut, tc.said) {
			t.Errorf("%q: exit %d, %q %s", tc.args, code, out, errOut)
		}
	}

	// With the agent, but no key or no terminal for it.
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "claude"), "#!/bin/sh\necho started\n", 0o755)
	env = append(env, "PATH="+bin)
	if code, out, errOut := spProcess(t, env, "mcp", "check", "claude"); code != 1 || out != "" || !strings.Contains(errOut, "needs a terminal. Run this in one: sp mcp check claude\n") || !strings.Contains(errOut, wantCheckPrompt) {
		t.Errorf("without a terminal: exit %d, %q %s", code, out, errOut)
	}
	for want, args := range map[string][]string{
		"run sp mcp install claude --sandbox sb1 first": {"claude", "--sandbox", "sb1"},
		"unknown agent \"vim\"":                         {"vim"},
		"usage: sp mcp check":                           {},
		"not a sandbox id":                              {"claude", "--sandbox", "../x"},
	} {
		if code, out, errOut := spProcess(t, env, append([]string{"mcp", "check"}, args...)...); code != 1 || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("%q: exit %d, %q %s", args, code, out, errOut)
		}
	}
	if len(a.got) > 0 {
		t.Errorf("asked the server: %v", a.got)
	}
}

// The agent gets the terminal, the prompt as one argument, and the saved key.
func TestMCPCheckStartsTheAgent(t *testing.T) {
	for agent, want := range map[string]string{
		"claude":   "1 [" + wantCheckPrompt + "]",
		"codex":    "1 [" + wantCheckPrompt + "]",
		"gemini":   "2 [--prompt-interactive] [" + wantCheckPrompt + "]",
		"opencode": "2 [--prompt] [" + wantCheckPrompt + "]",
	} {
		t.Run(agent, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			writeFile(t, filepath.Join(bin, agent), `#!/bin/sh
[ -t 0 ] && [ -t 1 ] && [ "$SAFEPIT_API_KEY" = "the saved key" ] && echo "has both"
printf '%s' "$#"
for a; do printf ' [%s]' "$a"; done
printf '\nend\n'
`, 0o755)
			conf := filepath.Join(mcpConfigDir(home), "safepit")
			writeFile(t, filepath.Join(conf, "mcp", "SAFEPIT_API_KEY"), "the saved key\n", 0o600)
			l := startOnTTY(t, map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "conf"), "SAFEPIT_API_KEY": ""}, "mcp", "check", agent)
			for end := time.Now().Add(20 * time.Second); !strings.Contains(l.output(), "end"); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("got %q", l.output())
				}
			}
			if got := strings.ReplaceAll(l.output(), "\r\n", "\n"); !strings.Contains(got, "has both\n"+want+"\nend") {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

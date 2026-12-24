//go:build linux || darwin

// Package codingagent holds the tests of the template's scripts; the image
// itself is checked by scripts/agent-probe and scripts/ssh-probe.
package codingagent

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// What an SSH session gets from exec's environment: the proxy and the
// placeholders, never the agent login's token, which would be written to disk
// and then into every snapshot.
func TestDevSSHEnvironment(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	cmd := exec.Command(bash, "dev-ssh", "environment")
	cmd.Env = []string{
		"CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-real-token",
		"HTTPS_PROXY=http://127.0.0.1:3128",
		"https_proxy=http://127.0.0.1:3128",
		"NO_PROXY=localhost,127.0.0.1",
		"SAFEPIT_SANDBOX_ID=sbtest",
		"ANTHROPIC_API_KEY=safepit-placeholder-anthropic",
		"MULTI=one\ntwo",
		"CR=one\rtwo",
		"EMPTY=",
		"WITH_EQUALS=a=b",
		"HOME=/root", "USER=root", "LOGNAME=root", "PATH=/usr/bin:/bin", "PWD=/workspace",
		"SHELL=/bin/sh", "TERM=xterm", "LD_PRELOAD=/x.so", "SSH_AUTH_SOCK=/tmp/a",
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	slices.Sort(got)
	want := []string{
		"ANTHROPIC_API_KEY=safepit-placeholder-anthropic",
		"EMPTY=",
		"HTTPS_PROXY=http://127.0.0.1:3128",
		"NO_PROXY=localhost,127.0.0.1",
		"SAFEPIT_SANDBOX_ID=sbtest",
		"WITH_EQUALS=a=b",
		"https_proxy=http://127.0.0.1:3128",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("environment:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(string(out), "real-token") {
		t.Fatal("the OAuth token is in the environment file")
	}
}

func TestDevSSHStartNeedsRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	out, err := exec.Command(bash, "dev-ssh", "start").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "run it as root") {
		t.Fatalf("start as a user: %v %s", err, out)
	}
}

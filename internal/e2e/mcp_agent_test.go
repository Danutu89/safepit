//go:build unix

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// What a model does all day, over /mcp/{id} and a real guest-agent.

type agentBox struct {
	*api
	t    *testing.T
	path string
}

func newAgentBox(t *testing.T) agentBox {
	t.Helper()
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	return agentBox{c, t, "/mcp/" + sb.ID}
}

type args = map[string]any

func (b agentBox) run(name string, a args) string {
	b.t.Helper()
	return b.ok(b.path, name, a)
}

func (b agentBox) refused(name string, a args, want string) {
	b.t.Helper()
	if text, failed := b.tool(b.path, name, a); !failed || !strings.Contains(text, want) {
		b.t.Errorf("%s %v: %v %q, want %q", name, a, failed, text, want)
	}
}

func (b agentBox) has(text string, want ...string) {
	b.t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			b.t.Errorf("no %q in %.500q", w, text)
		}
	}
}

func jobOf(t *testing.T, text string) int {
	t.Helper()
	m := regexp.MustCompile(`job (\d+)`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no job in %q", text)
	}
	n := 0
	fmt.Sscan(m[1], &n)
	return n
}

func TestMCPExecResults(t *testing.T) {
	b := newAgentBox(t)
	// Nothing found is an answer, not a failure of the tool.
	if text := b.run("exec", args{"command": "echo a | grep b"}); text != "exit_code: 1\n" {
		t.Errorf("grep: %q", text)
	}
	text := b.run("exec", args{"command": "echo first; head -c 20000000 /dev/zero | tr '\\0' x; echo; echo the error; exit 2"})
	if len(text) > 31_000 {
		t.Errorf("%d bytes", len(text))
	}
	b.has(text, "exit_code: 2\noutput truncated", "--- stdout ---\nfirst\nxxx", " bytes left out here ...]\n", "xxx\nthe error\n")
	m := regexp.MustCompile(`\[\.\.\. (\d+) bytes`).FindStringSubmatch(text)
	left := 0
	if m != nil {
		fmt.Sscan(m[1], &left)
	}
	if want := 20_000_017 - 30_000; left != want { // all that it printed, less what is here
		t.Errorf("%d bytes left out, want %d", left, want)
	}
	b.refused("exec", args{"command": "sleep 30", "timeout_ms": 100}, "timed out")
}

func TestMCPJob(t *testing.T) {
	b := newAgentBox(t)
	next := filepath.Join(t.TempDir(), "go")
	text := b.run("exec", args{"command": "echo one; until [ -e " + next + " ]; do sleep 0.01; done; echo two; exit 3", "wait_ms": 300})
	b.has(text, "still running after", "--- stdout ---\none\n", "offset=4")
	job := jobOf(t, text)
	b.has(b.run("job", args{"action": "list"}), fmt.Sprintf("job %d has been running", job), "echo one; until")
	b.has(b.run("job", args{"action": "logs", "job": job}), "has been running", "bytes 0 to 4 of 4", "one\n", "starts at offset=4")
	b.has(b.run("job", args{"action": "wait", "job": job, "offset": 4, "wait_ms": 50}), "has been running", "nothing new")
	if err := os.WriteFile(next, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	text = b.run("job", args{"action": "wait", "job": job, "offset": 4})
	b.has(text, "ended with exit_code 3", "bytes 4 to 8 of 8", "two\n")
	if strings.Contains(text, "one") || strings.Contains(text, "offset=") {
		t.Errorf("%q", text)
	}

	// The end of a long log, then the parts of it one after the other.
	job = jobOf(t, b.run("exec", args{"command": "seq 1 20000; echo é", "background": true}))
	text = b.run("job", args{"action": "wait", "job": job})
	b.has(text, "ended with exit_code 0", "20000\né\n", "only the end")
	if len(text) > 31_000 {
		t.Errorf("%d bytes", len(text))
	}
	all, at := "", 0
	for at >= 0 && len(all) < 200_000 {
		_, body, ok := strings.Cut(b.run("job", args{"action": "logs", "job": job, "offset": at}), " ---\n")
		if !ok {
			t.Fatal("no output")
		}
		at = -1
		if part, more, ok := strings.Cut(body, "[there is more: go on with offset="); ok {
			body = part
			fmt.Sscan(more, &at)
			if !strings.HasSuffix(all+body, "\n") || at != len(all)+len(body) { // a line cut in two gets a line break of the tool's
				body = body[:at-len(all)]
			}
		}
		all += body
	}
	if !strings.HasPrefix(all, "1\n2\n") || !strings.HasSuffix(all, "\n20000\né\n") || strings.Count(all, "\n") != 20001 {
		t.Errorf("%d bytes, %d lines", len(all), strings.Count(all, "\n"))
	}

	job = jobOf(t, b.run("exec", args{"command": "echo up; sleep 60", "wait_ms": 300}))
	b.has(b.run("job", args{"action": "kill", "job": job}), "was killed")
	b.has(b.run("job", args{"action": "logs", "job": job}), "killed by a signal", "up\n")
	b.has(b.run("job", args{"action": "kill", "job": job}), "already")

	b.refused("job", args{"action": "logs", "job": 1}, "there is no job 1. Jobs:")
	b.refused("job", args{"action": "wait"}, "job is required")
	b.refused("job", args{"action": "stop", "job": job}, "must be list, logs, wait or kill")
	if n := len(b.run("job", args{"action": "list"})); n > 2000 {
		t.Errorf("the list has %d bytes", n)
	}
}

func TestMCPReadAndEdit(t *testing.T) {
	b := newAgentBox(t)
	b.run("exec", args{"command": "seq 1 5000 > n; head -c 3000000 /dev/zero > zero; printf 'caf\\351 x\\nb\\r\\nc\\r\\n' > latin; chmod 750 latin; ln -s latin link; mkdir d; cd d; seq 1 700 | xargs touch"})

	text := b.run("read_file", args{"path": "n"})
	b.has(text, "1\n2\n", "\n2000\n[lines 1-2000 of 5000", "offset=2001")
	if text := b.run("read_file", args{"path": "n", "offset": 4999}); text != "4999\n5000\n[lines 4999-5000 of 5000, 23 KB in all]" {
		t.Errorf("the end: %q", text)
	}
	b.refused("read_file", args{"path": "zero"}, "zero is a binary file (3.0 MB)")
	b.refused("read_file", args{"path": "d"}, "d: is a directory; use list_files")
	b.refused("read_file", args{"path": "nope"}, "no such file")
	text = b.run("list_files", args{"path": "d"})
	b.has(text, "only the first 500 of 700 entries")
	if n := strings.Count(text, "\n"); n != 501 {
		t.Errorf("%d lines", n)
	}

	b.has(b.run("edit_file", args{"path": "n", "old_string": "\n77\n", "new_string": "\nseventy-seven\n"}), "replaced once in n, on line 76")
	b.has(b.run("read_file", args{"path": "n", "offset": 76, "limit": 3}), "76\nseventy-seven\n78\n")
	b.refused("edit_file", args{"path": "n", "old_string": "5000\n5001", "new_string": "x"}, "old_string is not in the file")
	b.refused("edit_file", args{"path": "n", "old_string": "499", "new_string": "x"}, "old_string is there 15 times, first on line 499")
	b.has(b.run("edit_file", args{"path": "n", "old_string": "499", "new_string": "", "replace_all": true}), "replaced 15 times")
	b.refused("edit_file", args{"path": "n", "old_string": "", "new_string": "x"}, "write_file")
	b.refused("edit_file", args{"path": "nope", "old_string": "a", "new_string": "x"}, "no such file")
	b.refused("edit_file", args{"path": "link", "old_string": "b\nc", "new_string": "x"}, `\r\n`)

	// Bytes that aren't text, the mode and a link to the file stay.
	b.run("edit_file", args{"path": "link", "old_string": " x", "new_string": " ș"})
	b.has(b.run("exec", args{"command": "od -An -tx1 latin | tr -d ' \\n'; echo; ls -l latin link | cut -c1-10"}),
		"636166e920c8990a620d0a630d0a\n", "-rwxr-x---\n", "\nl")
}

func TestMCPRefusesOtherArguments(t *testing.T) {
	b := newAgentBox(t)
	b.refused("exec", args{"command": "touch ran", "timeout": 5}, "unknown argument timeout; did you mean timeout_ms?")
	if text := b.run("list_files", args{}); text != "[the directory is empty]" {
		t.Errorf("the command ran: %q", text)
	}
}

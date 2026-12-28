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
	"time"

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
	if len(text) > 10_500 {
		t.Errorf("%d bytes", len(text))
	}
	b.has(text, "exit_code: 2\noutput truncated", "--- stdout ---\nfirst\nxxx", " bytes left out here ...]\n", "xxx\nthe error\n")
	m := regexp.MustCompile(`\[\.\.\. (\d+) bytes`).FindStringSubmatch(text)
	left := 0
	if m != nil {
		fmt.Sscan(m[1], &left)
	}
	if want := 20_000_017 - 10_000; left != want { // all that it printed, less what is here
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
	b.has(text, "ended with exit_code 0", "output of 108897 bytes ---\n1\n2\n", "bytes left out here; offset=", "20000\né\n")
	if len(text) > 10_500 {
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

	b.testLogsWait()

	b.refused("job", args{"action": "logs", "job": 1}, "there is no job 1. Jobs:")
	b.refused("job", args{"action": "wait"}, "job is required")
	b.refused("job", args{"action": "stop", "job": job}, "must be list, logs, wait or kill")
	if n := len(b.run("job", args{"action": "list"})); n > 2000 {
		t.Errorf("the list has %d bytes", n)
	}
}

// logs with a wait_ms returns when there is something to read, not before and
// not much later.
func (b agentBox) testLogsWait() {
	b.t.Helper()
	next := filepath.Join(b.t.TempDir(), "go")
	job := jobOf(b.t, b.run("exec", args{"command": "for i in 1 2; do until [ -e " + next + "$i ]; do sleep 0.01; done; echo line $i; done; exec sleep 60", "background": true}))
	// logs calls it, and says how long that took; meanwhile, what the job waits for.
	logs := func(a args, file string) (string, time.Duration) {
		b.t.Helper()
		if file != "" {
			time.AfterFunc(200*time.Millisecond, func() { os.WriteFile(file, nil, 0o600) })
		}
		a["action"], a["job"] = "logs", job
		began := time.Now()
		return b.run("job", a), time.Since(began)
	}
	const long = 20_000
	if text, took := logs(args{}, ""); !strings.Contains(text, "printed nothing so far") || took > 5*time.Second {
		b.t.Errorf("without a wait: %q after %s", text, took)
	}
	if text, took := logs(args{"offset": 0, "wait_ms": 100}, ""); !strings.Contains(text, "printed nothing so far") || took < 100*time.Millisecond {
		b.t.Errorf("a wait for nothing: %q after %s", text, took)
	}
	if text, took := logs(args{"wait_ms": long}, next+"1"); !strings.Contains(text, "line 1\n") || took > 10*time.Second {
		b.t.Errorf("the first output: %q after %s", text, took)
	}
	if text, took := logs(args{"wait_ms": long}, ""); !strings.Contains(text, "line 1\n") || took > 10*time.Second {
		b.t.Errorf("without an offset, what is there: %q after %s", text, took)
	}
	if text, took := logs(args{"offset": 7, "wait_ms": 100}, ""); !strings.Contains(text, "nothing new") || took < 100*time.Millisecond {
		b.t.Errorf("nothing new: %q after %s", text, took)
	}
	if text, took := logs(args{"offset": 7, "wait_ms": long}, next+"2"); !strings.Contains(text, "line 2\n") || strings.Contains(text, "line 1") || took > 10*time.Second {
		b.t.Errorf("the next output: %q after %s", text, took)
	}
	time.AfterFunc(200*time.Millisecond, func() { b.tool(b.path, "job", args{"action": "kill", "job": job}) })
	if text, took := logs(args{"offset": 14, "wait_ms": long}, ""); !strings.Contains(text, "killed by a signal") || took > 10*time.Second {
		b.t.Errorf("the end of the job: %q after %s", text, took)
	}
}

func TestMCPReadAndEdit(t *testing.T) {
	b := newAgentBox(t)
	b.run("exec", args{"command": "seq 1 5000 > n; head -c 3000000 /dev/zero > zero; printf 'caf\\351 x\\nb\\r\\nc\\r\\n' > latin; chmod 750 latin; ln -s latin link; mkdir d; cd d; seq 1 700 | xargs touch"})

	text := b.run("read_file", args{"path": "n"})
	b.has(text, "1\n2\n", "\n2000\n[lines 1-2000 of 5000", "offset=2001, or find a line with grep -n")
	b.run("exec", args{"command": "seq -f 'a line with the number %g' 1 5000 > wide; head -c 25000 /dev/zero | tr '\\0' z > one"})
	text = b.run("read_file", args{"path": "wide"})
	if at := strings.LastIndex(text, "["); at > 10_000 || at < 9_900 || text[at-1] != '\n' {
		t.Errorf("%d bytes, then %q", at, text[max(0, at):])
	}
	// A line that is longer than an answer can be read to its end as the answer says.
	text = b.run("read_file", args{"path": "one"})
	_, how, ok := strings.Cut(text, "read on with exec: ")
	if !ok || !strings.HasPrefix(text, strings.Repeat("z", 10_000)+"\n[") {
		t.Errorf("a long line: %.100q", text)
	}
	if text := b.run("exec", args{"command": strings.TrimSuffix(how, "]")}); text != "exit_code: 0\n--- stdout ---\n"+strings.Repeat("z", 10_000)+"\n" {
		t.Errorf("%q: %d bytes, %.200q", how, len(text), text)
	}
	// And a file that exec cut, from where the gap begins.
	b.has(b.run("exec", args{"command": "cat wide"}), "read_file with path=wide and offset=")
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

//go:build unix

package guest

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// newUserGuest is an agent that may switch users, as in a VM. Its workdir is
// open to everyone; the logs of background commands are in state.
func newUserGuest(t *testing.T) (c *Client, dir, state string) {
	t.Helper()
	dir, state = t.TempDir(), t.TempDir()
	if err := os.Chmod(filepath.Dir(dir), 0o755); err != nil { // the directory of the test is private
		t.Fatal(err)
	}
	s, err := New(Config{Root: "/", Workdir: dir, StateDir: state, SwitchUser: true,
		Env: map[string]string{"HOME": "/sandbox-home", "A": "sandbox"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return &Client{Base: ts.URL, HTTP: ts.Client()}, dir, state
}

func TestExecUserIsRefused(t *testing.T) {
	_, local := newTestGuest(t)
	vm, _, _ := newUserGuest(t)
	for _, tc := range []struct {
		name, user, want string
		c                *Client
	}{
		{"without isolation", "root", "user is not supported here", local},
		{"unknown", "no-such-user", `there is no user "no-such-user"`, vm},
		{"a number", "0", `there is no user "0"`, vm},
	} {
		for _, background := range []bool{false, true} {
			_, err := tc.c.Exec(t.Context(), proto.ExecRequest{Shell: "id", User: tc.user, Background: background})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s, background %v: %v", tc.name, background, err)
			}
		}
		if _, err := tc.c.ExecStream(t.Context(), proto.ExecRequest{Shell: "id", User: tc.user}, func(proto.ExecEvent) {}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s, stream: %v", tc.name, err)
		}
	}
}

func TestExecAsAnotherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	daemon, err := user.Lookup("daemon")
	if err != nil {
		t.Skip(err)
	}
	groups, err := exec.Command("id", "-G", "daemon").Output()
	if err != nil {
		t.Fatal(err)
	}
	c, dir, state := newUserGuest(t)
	run := func(req proto.ExecRequest) string {
		t.Helper()
		if req.User == "" {
			req.User = "daemon"
		}
		res, err := c.Exec(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 0 || res.Error != "" {
			t.Fatalf("%+v: %+v", req, res)
		}
		return res.Stdout
	}

	if got, want := run(proto.ExecRequest{Shell: "id -u; id -g; id -G"}), daemon.Uid+"\n"+daemon.Gid+"\n"+string(groups); got != want {
		t.Errorf("ids %q, want %q", got, want)
	}
	const vars = `echo "$HOME $USER $LOGNAME $A"; pwd`
	if got, want := run(proto.ExecRequest{Shell: vars}), daemon.HomeDir+" daemon daemon sandbox\n"+daemon.HomeDir+"\n"; got != want {
		t.Errorf("environment and directory %q, want %q", got, want)
	}
	if got, want := run(proto.ExecRequest{Shell: vars, Cwd: dir, Env: map[string]string{"HOME": "/h", "A": "exec"}}), "/h daemon daemon exec\n"+dir+"\n"; got != want {
		t.Errorf("with cwd and env %q, want %q", got, want)
	}
	if nobody, err := user.Lookup("nobody"); err == nil {
		if _, err := os.Stat(nobody.HomeDir); os.IsNotExist(err) {
			if got := run(proto.ExecRequest{Shell: "pwd", User: "nobody"}); got != dir+"\n" {
				t.Errorf("without a home it runs in %q, want %q", got, dir)
			}
		}
	}

	closed := t.TempDir()
	if err := os.Chmod(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "pwd", User: "daemon", Cwd: closed})
	if err != nil || res.ExitCode != -1 || !strings.Contains(res.Error, "to enter "+closed) {
		t.Errorf("a directory closed to the user: %+v, %v", res, err)
	}

	// Opened by path, they are subject to the permissions of the pipe or file.
	const byPath = "echo out > /dev/stdout; echo err > /dev/stderr"
	res, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "cat /dev/stdin; " + byPath, User: "daemon", Stdin: "in\n"})
	if err != nil || res.Stdout != "in\nout\n" || res.Stderr != "err\n" {
		t.Errorf("standard files by path: %+v, %v", res, err)
	}
	var out, errOut strings.Builder
	code, err := c.ExecStream(t.Context(), proto.ExecRequest{Shell: byPath + "; exit 3", User: "daemon"}, func(ev proto.ExecEvent) {
		switch ev.Type {
		case "stdout":
			out.WriteString(ev.Data)
		case "stderr":
			errOut.WriteString(ev.Data)
		}
	})
	if err != nil || code != 3 || out.String() != "out\n" || errOut.String() != "err\n" {
		t.Errorf("stream: code %d, %q, %q, %v", code, out.String(), errOut.String(), err)
	}
	bg, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "id -u >> /dev/stdout; echo err >> /dev/stderr; echo end", User: "daemon", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		b, _ := os.ReadFile(filepath.Join(state, fmt.Sprintf("proc-%d.log", bg.PID)))
		log := string(b)
		if strings.Contains(log, "end\n") {
			if log != daemon.Uid+"\nerr\nend\n" {
				t.Errorf("background log %q", log)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("background log %q", log)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// All the output arrives, however large, and what outlives the command doesn't
// hold the answer.
func TestExecAsAnotherUserEnds(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	c, _, _ := newUserGuest(t)
	res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "head -c 3000000 /dev/zero | tr '\\0' x", User: "daemon"})
	if err != nil || len(res.Stdout) != 3000000 || res.ExitCode != 0 {
		t.Fatalf("%d bytes, exit code %d, %v", len(res.Stdout), res.ExitCode, err)
	}
	// The input nobody reads doesn't hold it either.
	res, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "exit 4", User: "daemon", Stdin: strings.Repeat("x", 500000)})
	if err != nil || res.ExitCode != 4 {
		t.Fatalf("unread input: %+v, %v", res, err)
	}
	start := time.Now()
	res, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "sleep 60 & echo started", User: "daemon", TimeoutMs: 30000})
	if err != nil || res.Stdout != "started\n" || time.Since(start) > 15*time.Second {
		t.Fatalf("after %v: %+v, %v", time.Since(start), res, err)
	}
	res, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "sleep 60", User: "daemon", TimeoutMs: 200})
	if err != nil || !res.TimedOut {
		t.Fatalf("timeout: %+v, %v", res, err)
	}
}

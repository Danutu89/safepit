//go:build unix

package guest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func (x *logFixture) exec(req proto.ExecRequest) proto.ExecResult {
	x.t.Helper()
	res, err := x.c.Exec(x.t.Context(), req)
	if err != nil {
		x.t.Fatal(err)
	}
	return res
}

func (x *logFixture) proc(pid int) proto.Process {
	x.t.Helper()
	list, err := x.c.Procs(x.t.Context())
	if err != nil {
		x.t.Fatal(err)
	}
	for _, p := range list {
		if p.PID == pid {
			return p
		}
	}
	x.t.Fatalf("no process %d in %+v", pid, list)
	return proto.Process{}
}

var roomyLogs = logLimits{size: 1 << 20, keep: 1 << 19, finished: 16, grace: time.Minute}

// A command that is still running after wait_ms goes on, and its log has what
// it printed before and after that.
func TestExecOutlivesItsWait(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	next := filepath.Join(t.TempDir(), "go")
	res := x.exec(proto.ExecRequest{
		Shell:  `echo before; echo oops >&2; until [ -e "$NEXT" ]; do sleep 0.01; done; echo after; exit 3`,
		Env:    map[string]string{"NEXT": next},
		WaitMs: 300,
	})
	if !res.Running || res.PID == 0 || res.Stdout != "before\n" || res.Stderr != "oops\n" || res.TimedOut || res.Error != "" {
		t.Fatalf("while it runs: %+v", res)
	}
	if p := x.proc(res.PID); !p.Running || len(p.Cmd) != 3 {
		t.Fatalf("listed as %+v", p)
	}
	if st := x.s.Status(); st.Background != 1 || st.InFlight != 0 {
		t.Errorf("the sandbox would sleep under it: %+v", st)
	}
	if err := os.WriteFile(next, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.until("it ends", func() bool { return !x.running(res.PID) })
	if p := x.proc(res.PID); p.ExitCode != 3 || p.TimedOut || p.OOMKilled {
		t.Errorf("ended as %+v", p)
	}
	// Two streams: their order in the log isn't promised, only that all is there.
	_, log, _, end := x.log(res.PID, "")
	if len(log) != len("before\noops\nafter\n") || !strings.Contains(log, "before\n") || !strings.Contains(log, "oops\n") || !strings.HasSuffix(log, "after\n") || end != int64(len(log)) {
		t.Errorf("log %q, end %d", log, end)
	}
}

// In time, nothing tells that there was a limit.
func TestExecWithinItsWait(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	res := x.exec(proto.ExecRequest{Shell: "cat; echo err >&2; exit 4", Stdin: "in\n", WaitMs: 20_000})
	res.DurationMs = 0
	if want := (proto.ExecResult{ExitCode: 4, Stdout: "in\n", Stderr: "err\n"}); res != want {
		t.Errorf("%+v, want %+v", res, want)
	}
	if res := x.exec(proto.ExecRequest{Shell: "sleep 30", WaitMs: 20_000, TimeoutMs: 100}); !res.TimedOut || res.Running {
		t.Errorf("a timeout before the end of the wait: %+v", res)
	}
	if res := x.exec(proto.ExecRequest{Cmd: []string{"/no/such/command"}, WaitMs: 20_000}); res.Error == "" || res.Running || res.PID != 0 {
		t.Errorf("a command that isn't there: %+v", res)
	}
	if list, err := x.c.Procs(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("processes left: %+v, %v", list, err)
	}
	if files, err := os.ReadDir(x.state); err != nil || len(files) != 0 {
		t.Errorf("files left: %v, %v", files, err)
	}
}

func TestExecTimeoutGoesOnAfterItsWait(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	res := x.exec(proto.ExecRequest{Shell: "echo hi; sleep 30", WaitMs: 50, TimeoutMs: 400})
	if !res.Running {
		t.Fatalf("%+v", res)
	}
	x.until("the timeout ends it", func() bool { return !x.running(res.PID) })
	if p := x.proc(res.PID); !p.TimedOut || p.ExitCode == 0 {
		t.Errorf("ended as %+v", p)
	}
}

func TestKillAfterTheWait(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	res := x.exec(proto.ExecRequest{Shell: "sleep 30 & sleep 30", WaitMs: 50})
	if err := x.c.Kill(t.Context(), res.PID); err != nil {
		t.Fatal(err)
	}
	x.until("it ends", func() bool { return !x.running(res.PID) })
	if p := x.proc(res.PID); p.TimedOut || p.ExitCode == 0 {
		t.Errorf("ended as %+v", p)
	}
}

// The log keeps the limits of any other, while the agent writes it itself.
func TestLogAfterTheWaitIsBounded(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 256 << 10, keep: 128 << 10, finished: 16, grace: time.Minute})
	next := filepath.Join(t.TempDir(), "go")
	const lines = 20000 // of 102 bytes
	res := x.exec(proto.ExecRequest{
		Shell:  `seq -f 'line %07.0f ` + strings.Repeat("x", 88) + `' 1 20000; until [ -e "$NEXT" ]; do sleep 0.01; done; echo last`,
		Env:    map[string]string{"NEXT": next},
		WaitMs: 1000,
	})
	if !res.Running {
		t.Fatalf("%+v", res)
	}
	x.until("all is in the log", func() bool { _, _, _, end := x.log(res.PID, ""); return end == lines*102 })
	if fi, err := os.Stat(x.path(res.PID)); err != nil || fi.Size() > 256<<10 {
		t.Errorf("the log: %v, %v", fi.Size(), err)
	}
	_, log, from, _ := x.log(res.PID, "")
	if !strings.HasPrefix(log, droppedMark+"line ") || !strings.HasSuffix(log, "\n") || from == 0 {
		t.Errorf("from %d: %.120q", from, log)
	}
	if err := os.WriteFile(next, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.until("it ends", func() bool { return !x.running(res.PID) })
	if _, log, _, _ := x.log(res.PID, "?offset=2040000"); log != "last\n" {
		t.Errorf("the end: %q", log)
	}
}

// Who goes away while still waiting takes the command along, as without wait_ms.
func TestClientLeavesDuringTheWait(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	pid := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.c.Exec(ctx, proto.ExecRequest{Shell: `echo > "$P"; exec sleep 30`, Env: map[string]string{"P": pid}, WaitMs: 20_000})
	}()
	waitFor(t, "the command starts", exists(pid))
	cancel()
	<-done
	x.until("the command ends", func() bool { return x.s.Status().InFlight == 0 })
	if n := x.s.Status().Background; n != 0 {
		t.Errorf("%d processes left", n)
	}
}

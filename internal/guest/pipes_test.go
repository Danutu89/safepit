//go:build linux || darwin

package guest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const heldOpen = "exec: WaitDelay expired before I/O complete"

// execUsers is who the commands of a test run as: "" is the user of the agent.
func execUsers(t *testing.T) []string {
	if os.Getuid() == 0 {
		return []string{"", "daemon"}
	}
	t.Log("not root: only as the user of the agent")
	return []string{""}
}

// What a command leaves behind with its output open, quiet or not, holds the
// answer for waitDelay. Only a command that ended well is reported as failed.
func TestExecWhatHoldsTheOutputIsNotAwaited(t *testing.T) {
	c, _, _ := newUserGuest(t)
	for _, as := range execUsers(t) {
		for name, left := range map[string]string{"quiet": "sleep 60 & echo $! >&2", "writes": "yes & echo $! >&2"} {
			for _, code := range []int{0, 7} {
				for _, stream := range []bool{false, true} {
					t.Run(name+",user="+as+",exit="+strconv.Itoa(code)+",stream="+strconv.FormatBool(stream), func(t *testing.T) {
						t.Parallel()
						req := proto.ExecRequest{Shell: "echo first; " + left + "; exit " + strconv.Itoa(code), User: as}
						var took time.Duration // of the agent
						start, first, pid, msg, got := time.Now(), "", "", "", 0
						if stream {
							var err error
							got, err = c.ExecStream(t.Context(), req, func(ev proto.ExecEvent) {
								switch {
								case ev.Type == "stdout" && len(first) < 6:
									first += ev.Data
								case ev.Type == "stderr":
									pid += ev.Data
								case ev.Type == "error":
									msg = ev.Data
								}
							})
							if err != nil {
								t.Fatal(err)
							}
							took = time.Since(start)
						} else {
							res, err := c.Exec(t.Context(), req)
							if err != nil {
								t.Fatal(err)
							}
							first, pid, msg, got = res.Stdout, res.Stderr, res.Error, res.ExitCode
							// Not the time that 8 MiB of JSON take, several
							// seconds with the race detector.
							took = time.Duration(res.DurationMs) * time.Millisecond
						}
						if n, err := strconv.Atoi(strings.TrimSpace(pid)); err != nil {
							t.Errorf("pid %q", pid)
						} else {
							syscall.Kill(n, syscall.SIGKILL)
						}
						wantCode, wantMsg := code, ""
						if code == 0 {
							wantCode, wantMsg = -1, heldOpen
						}
						if got != wantCode || msg != wantMsg || !strings.HasPrefix(first, "first\n") {
							t.Errorf("exit %d, error %q, output %.20q; want %d, %q", got, msg, first, wantCode, wantMsg)
						}
						if took < waitDelay || took > waitDelay+8*time.Second {
							t.Errorf("answered after %v", took)
						}
					})
				}
			}
		}
	}
}

// The same for its input, which only holds a command of the agent's own user.
func TestExecWhatHoldsTheInput(t *testing.T) {
	c, _, _ := newUserGuest(t)
	for _, as := range execUsers(t) {
		res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "exec 3<&0; sleep 60 <&3 3<&- >/dev/null 2>&1 & echo $!", User: as, Stdin: strings.Repeat("x", 500000)})
		if err != nil {
			t.Fatal(err)
		}
		if n, err := strconv.Atoi(strings.TrimSpace(res.Stdout)); err != nil {
			t.Errorf("pid %q", res.Stdout)
		} else {
			syscall.Kill(n, syscall.SIGKILL)
		}
		wantCode, wantMsg := -1, heldOpen
		if as != "" {
			wantCode, wantMsg = 0, ""
		}
		if res.ExitCode != wantCode || res.Error != wantMsg {
			t.Errorf("user %q: %+v, want exit code %d, error %q", as, res, wantCode, wantMsg)
		}
	}
}

// Input that nobody reads and scripts that open their output by its path.
func TestExecPipes(t *testing.T) {
	c, _, _ := newUserGuest(t)
	for _, as := range execUsers(t) {
		res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "exit 4", User: as, Stdin: strings.Repeat("x", 500000)})
		if err != nil || res.ExitCode != 4 || res.Error != "" {
			t.Errorf("user %q, unread input: %+v, %v", as, res, err)
		}
		res, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "exec 0<&-; echo done", User: as, Stdin: strings.Repeat("x", 500000)})
		if err != nil || res.ExitCode != 0 || res.Stdout != "done\n" || res.Error != "" {
			t.Errorf("user %q, closed input: %+v, %v", as, res, err)
		}
		res, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "cat /dev/stdin; echo out > /dev/stdout; echo err > /dev/stderr", User: as, Stdin: "in\n"})
		if err != nil || res.ExitCode != 0 || res.Stdout != "in\nout\n" || res.Stderr != "err\n" {
			t.Errorf("user %q, by path: %+v, %v", as, res, err)
		}
	}
}

// stuckConn is a connection whose client doesn't read: what has an event of an
// exec in it waits until free is closed.
type stuckConn struct {
	net.Conn
	stuck func()
	free  <-chan struct{}
}

func (c *stuckConn) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "event: stdout") {
		select {
		case <-c.free:
		default:
			c.stuck()
			<-c.free
		}
	}
	return c.Conn.Write(p)
}

type stuckListener struct {
	net.Listener
	stuck func()
	free  <-chan struct{}
}

func (l stuckListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &stuckConn{c, l.stuck, l.free}, nil
}

// stuckExec is a streaming exec whose client doesn't read until free.
type stuckExec struct {
	free   func()
	leave  func()        // the client closes the connection
	served chan struct{} // closed when the agent is done with it
	ctx    *ownDeadline  // of the command
	done   chan struct{}
	raw    []byte // once done is closed
}

// startStuck returns once the command has exited, with its output still in the
// pipe. shell must write no more than a pipe holds.
func startStuck(t *testing.T, as, shell string) *stuckExec {
	t.Helper()
	dir := t.TempDir()
	if err := errors.Join(os.Chmod(filepath.Dir(dir), 0o755), os.Chmod(dir, 0o777)); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Root: "/", Workdir: dir, StateDir: t.TempDir(), SwitchUser: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	free, stuck := make(chan struct{}), make(chan struct{})
	e := &stuckExec{free: sync.OnceFunc(func() { close(free) }), done: make(chan struct{}), served: make(chan struct{})}
	e.ctx = &ownDeadline{Context: context.Background(), passed: make(chan struct{}), asked: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(e.served)
		var req proto.ExecRequest
		if decodeJSON(w, r, &req) {
			s.execStream(e.ctx, w, req)
		}
	}))
	srv.Listener = stuckListener{srv.Listener, sync.OnceFunc(func() { close(stuck) }), free}
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(e.free)
	body, _ := json.Marshal(proto.ExecRequest{Shell: "echo $$ > pid.tmp; mv pid.tmp pid; " + shell, Cwd: dir, User: as})
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	e.leave = func() { resp.Body.Close() }
	go func() {
		defer close(e.done)
		defer resp.Body.Close()
		e.raw, _ = io.ReadAll(resp.Body)
	}()
	select {
	case <-stuck:
	case <-time.After(10 * time.Second):
		t.Fatal("the client isn't stuck")
	}
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command to exit", func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH })
	return e
}

// finish lets the client read, and returns what it got.
func (e *stuckExec) finish(t *testing.T) (stdout string, rest []proto.ExecEvent) {
	t.Helper()
	e.free()
	select {
	case <-e.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the answer doesn't end")
	}
	if err := ReadSSE(strings.NewReader(string(e.raw)), func(ev proto.ExecEvent) {
		if ev.Type == "stdout" && len(rest) == 0 {
			stdout += ev.Data
		} else {
			rest = append(rest, ev)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return stdout, rest
}

// numbers is the output of seq 1 11000: less than a pipe holds, and more than
// is read from it at once.
var numbers = func() string {
	var b strings.Builder
	for i := 1; i <= 11000; i++ {
		b.WriteString(strconv.Itoa(i) + "\n")
	}
	return b.String()
}()

func wantExit(t *testing.T, rest []proto.ExecEvent, msg string, code int) {
	t.Helper()
	want := []proto.ExecEvent{{Type: "exit", ExitCode: code}}
	if msg != "" {
		want = []proto.ExecEvent{{Type: "error", Data: msg}, want[0]}
	}
	if len(rest) != len(want) || rest[0] != want[0] || rest[len(rest)-1] != want[len(want)-1] {
		t.Errorf("after the output: %+v, want %+v", rest, want)
	}
}

// A client that doesn't read for longer than waitDelay gets all the output of a
// command that has long exited, and how it ended.
func TestExecStreamStuckClientGetsAllTheOutput(t *testing.T) {
	for _, as := range execUsers(t) {
		for _, code := range []int{0, 7} {
			t.Run("user="+as+",exit="+strconv.Itoa(code), func(t *testing.T) {
				t.Parallel()
				e := startStuck(t, as, "seq 1 11000; exit "+strconv.Itoa(code))
				time.Sleep(waitDelay + 500*time.Millisecond)
				out, rest := e.finish(t)
				if out != numbers {
					t.Errorf("%d bytes of %d arrived", len(out), len(numbers))
				}
				wantExit(t, rest, "", code)
			})
		}
	}
}

// Also when something it left behind goes on writing. That one's output is cut.
func TestExecStreamStuckClientAndAWriterLeftBehind(t *testing.T) {
	for _, as := range execUsers(t) {
		for code, want := range map[int]int{0: -1, 7: 7} {
			t.Run("user="+as+",exit="+strconv.Itoa(code), func(t *testing.T) {
				t.Parallel()
				e := startStuck(t, as, "seq 1 11000; yes & exit "+strconv.Itoa(code))
				time.Sleep(waitDelay + 500*time.Millisecond)
				start := time.Now()
				out, rest := e.finish(t)
				if took := time.Since(start); took > 5*time.Second {
					t.Errorf("the answer ended %v after the client was back", took)
				}
				if !strings.HasPrefix(out, numbers) {
					t.Errorf("%d bytes arrived, not all the %d of the command first", len(out), len(numbers))
				}
				msg := ""
				if code == 0 {
					msg = heldOpen
				}
				wantExit(t, rest, msg, want)
			})
		}
	}
}

// A client that leaves instead doesn't keep the agent, whatever goes on writing.
func TestExecStreamStuckClientThatLeaves(t *testing.T) {
	for _, as := range execUsers(t) {
		t.Run("user="+as, func(t *testing.T) {
			t.Parallel()
			e := startStuck(t, as, "seq 1 11000; yes & exit 0")
			e.leave()
			e.free()
			select {
			case <-e.served:
			case <-time.After(waitDelay + 8*time.Second):
				t.Error("the agent is still busy with it")
			}
		})
	}
}

// A timeout that passes while the output is still on its way is not the
// command's, which had exited.
func TestExecStreamTimeoutAfterTheExit(t *testing.T) {
	for _, as := range execUsers(t) {
		t.Run("user="+as, func(t *testing.T) {
			e := startStuck(t, as, "seq 1 11000; exit 7")
			select {
			case <-e.ctx.asked:
			case <-time.After(time.Second):
			}
			close(e.ctx.passed)
			out, rest := e.finish(t)
			if out != numbers {
				t.Errorf("%d bytes of %d arrived", len(out), len(numbers))
			}
			wantExit(t, rest, "", 7)
		})
	}
}

func openFiles(t *testing.T) int {
	t.Helper()
	d, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fds, err := d.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	return len(fds)
}

// Whatever happens to a command, the agent keeps none of its pipes.
func TestExecLeavesNoPipesOpen(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // it closes what is forgotten
	s, _ := newTestGuest(t)
	h := s.ControlHandler()
	do := func(ctx context.Context, req proto.ExecRequest, accept string) {
		b, _ := json.Marshal(req)
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/exec", strings.NewReader(string(b)))
		r.Header.Set("Accept", accept)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	big := strings.Repeat("x", 200000)
	var before int
	for i := range 11 {
		for _, accept := range []string{"application/json", "text/event-stream"} {
			do(t.Context(), proto.ExecRequest{Shell: "cat; echo err >&2", Stdin: big}, accept)
			do(t.Context(), proto.ExecRequest{Shell: "exit 3", Stdin: big}, accept)
			do(t.Context(), proto.ExecRequest{Cmd: []string{"/no/such/command"}, Stdin: big}, accept)
			do(t.Context(), proto.ExecRequest{Shell: "sleep 60", TimeoutMs: 20, Stdin: big}, accept)
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(10*time.Millisecond, cancel)
			do(ctx, proto.ExecRequest{Shell: "echo out; sleep 60"}, accept)
		}
		if i == 0 {
			before = openFiles(t)
		}
	}
	waitFor(t, "the pipes to be closed", func() bool { return openFiles(t) <= before })
}

// Output that can't be read is never lost in silence, whatever the exit code.
func TestExecSaysWhenOutputIsLost(t *testing.T) {
	for script, want := range map[string]int{"exit 0": -1, "exit 7": 7, "kill -9 $$": -1} {
		c := exec.Command("/bin/sh", "-c", "read x; "+script)
		configureProc(c, false)
		var out limitedBuffer
		c.Stdin, c.Stdout = strings.NewReader("go\n"), &out
		p, err := newPipes(c)
		if err != nil {
			t.Fatal(err)
		}
		p.parent[1].Close() // stdout
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		p.started()
		code, timedOut, msg := exitInfo(p.wait(c.Wait()))
		if code != want || timedOut || !strings.HasPrefix(msg, "some of the output was lost: ") {
			t.Errorf("%s: exit %d, timed out %v, %q", script, code, timedOut, msg)
		}
	}
}

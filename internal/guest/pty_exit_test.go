//go:build linux || darwin

package guest

import (
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

// countedConn counts the output written to it. A frame is a single Write.
type countedConn struct {
	net.Conn
	out *atomic.Int64
}

func (c countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if p[0] == ptywire.Stdout && n == len(p) {
		c.out.Add(int64(len(p) - 5))
	}
	return n, err
}

type countedListener struct {
	net.Listener
	out atomic.Int64
}

func (l *countedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	_ = c.(*net.TCPConn).SetWriteBuffer(4096) // so that it takes little to fill
	return countedConn{c, &l.out}, nil
}

// stuckPTY is a terminal whose client doesn't read. The connection is full, and
// so the agent waits in a write.
type stuckPTY struct {
	*ptySession
	s    *Server
	tcp  *net.TCPConn
	sent string // what is before the output of the last command
	pid  int    // of the command
}

// startStuckPTY fills the connection of a client that doesn't read, then runs
// last and returns once the command has exited. What last writes must fit in the
// terminal.
func startStuckPTY(t *testing.T, last string) *stuckPTY {
	t.Helper()
	s, _ := newTestGuest(t)
	s.pingEvery = 20 * time.Millisecond
	srv := httptest.NewUnstartedServer(s.ControlHandler())
	l := &countedListener{Listener: srv.Listener}
	srv.Listener = l
	srv.Start()
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })

	dir := t.TempDir()
	fifo := filepath.Join(dir, "more")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	more, err := os.OpenFile(fifo, os.O_RDWR, 0) // a writer that waits for no reader
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { more.Close() })
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tcp := conn.(*net.TCPConn)
	_ = tcp.SetReadBuffer(4096)
	p := &stuckPTY{s: s, tcp: tcp, ptySession: ptyOver(t, tcp, proto.PTYStartRequest{Env: map[string]string{"DIR": dir},
		Shell: `stty -opost; echo $$ > "$DIR/pid"; while read x < "$DIR/more" && [ "$x" = more ]; do printf '%01000d\n' 0; done; ` + last})}
	for stuck := false; !stuck; {
		if len(p.sent) > 32<<20 {
			t.Fatal("the connection doesn't fill")
		}
		if _, err := more.WriteString("more\n"); err != nil {
			t.Fatal(err)
		}
		p.sent += strings.Repeat("0", 1000) + "\n"
		// One that is only slow makes the test easier, not wrong.
		for end := time.Now().Add(300 * time.Millisecond); !stuck && l.out.Load() != int64(len(p.sent)); time.Sleep(time.Millisecond) {
			stuck = time.Now().After(end)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	if p.pid, err = strconv.Atoi(strings.TrimSpace(string(b))); err != nil {
		t.Fatal(err)
	}
	if _, err := more.WriteString("last\n"); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "darwin" { // where the exit waits for the output to be read
		p.waitExit()
	}
	return p
}

// stay lets the client read again, after much longer than drainWait.
func (p *stuckPTY) stay() {
	time.Sleep(4 * drainWait)
	_ = p.tcp.SetReadBuffer(1 << 20)
}

func (p *stuckPTY) waitExit() {
	p.t.Helper()
	waitFor(p.t, "the command to exit", func() bool { return syscall.Kill(p.pid, 0) == syscall.ESRCH })
}

// last is seq 1 600 on a terminal.
var last = func() string {
	var b strings.Builder
	for i := 1; i <= 600; i++ {
		b.WriteString(strconv.Itoa(i) + "\n")
	}
	return b.String()
}()

// The output is on its way for longer than drainWait after the command exited,
// because of its client: all of it arrives, and then how the command ended.
func TestPTYStuckClientGetsAllTheOutput(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(fmt.Sprint("exit=", code), func(t *testing.T) {
			t.Parallel()
			p := startStuckPTY(t, fmt.Sprint("seq 1 600; exit ", code))
			p.stay()
			p.wantExit(code)
			if got, want := p.out.String(), p.sent+last; got != want {
				t.Errorf("%d bytes arrived, want %d; after what filled the connection: %q", len(got), len(want), strings.TrimPrefix(got, p.sent))
			}
			if b, err := io.ReadAll(p.conn); len(b) != 0 || err != nil {
				t.Errorf("after the last frame: %q, %v", b, err)
			}
		})
	}
}

// Also when something it left behind goes on writing. That one's output is cut.
func TestPTYStuckClientAndAWriterLeftBehind(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(fmt.Sprint("exit=", code), func(t *testing.T) {
			t.Parallel()
			p := startStuckPTY(t, fmt.Sprint("trap '' HUP; seq 1 600; yes & exit ", code))
			p.stay()
			p.wantExit(code)
			got, ok := strings.CutPrefix(p.out.String(), p.sent+last)
			if !ok {
				t.Fatalf("%d bytes arrived, not all the %d of the command first", p.out.Len(), len(p.sent+last))
			}
			if rest := strings.TrimLeft(got, "y\n"); rest != "" {
				t.Errorf("after them: %q", rest)
			}
			if b, err := io.ReadAll(p.conn); len(b) != 0 || err != nil {
				t.Errorf("after the last frame: %q, %v", b, err)
			}
		})
	}
}

// A client that leaves instead doesn't keep the agent.
func TestPTYStuckClientThatLeaves(t *testing.T) {
	for name, sh := range map[string]string{"nothing": "seq 1 600", "quiet": "trap '' HUP; seq 1 600; sleep 5 &", "writes": "trap '' HUP; seq 1 600; yes &"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := startStuckPTY(t, sh)
			p.conn.Close()
			waitFor(t, "the session to end", func() bool { return p.s.inFlight.Load() == 0 })
			p.waitExit()
		})
	}
}

// What a command leaves behind with the terminal open, quiet or not, doesn't
// keep a session whose client reads. On macOS it loses the terminal at once.
func TestPTYWhatHoldsTheTerminalIsNotAwaited(t *testing.T) {
	s, _ := newTestGuest(t)
	for name, left := range map[string]string{
		"quiet":  "sleep 600 & echo $!.",
		"slow":   "while echo tick; do sleep 0.01; done &",
		"writes": "yes &",
	} {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprintf("%s,exit=%d", name, code), func(t *testing.T) {
				p := startPTYSession(t, s, proto.PTYStartRequest{Shell: fmt.Sprintf("trap '' HUP; echo first; %s exit %d", left+"\n", code)})
				start := time.Now()
				p.wantExit(code)
				if took := time.Since(start); took > drainWait+5*time.Second {
					t.Errorf("ended after %v", took)
				}
				if name == "quiet" {
					out := strings.TrimPrefix(p.out.String(), "first\r\n")
					pid, err := strconv.Atoi(strings.TrimSuffix(out, ".\r\n"))
					if err != nil {
						t.Fatalf("output %q", p.out.String())
					}
					if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
						t.Errorf("what it left behind is gone: %v", err)
					}
				}
				if !strings.Contains(p.out.String(), "first\r\n") {
					t.Errorf("output %.100q", p.out.String())
				}
			})
		}
	}
	waitFor(t, "the sessions to be over", func() bool { return s.inFlight.Load() == 0 })
}

// recorder is a connection that takes everything.
type recorder struct {
	out     int    // bytes of output
	written func() // called after each frame
}

func (r *recorder) Write(p []byte) (int, error) {
	r.out += len(p) - 5
	r.written()
	return len(p), nil
}

func (*recorder) Read([]byte) (int, error) { return 0, io.EOF }
func (*recorder) Close() error             { return nil }

// fullTerminal is a terminal that something has open, and fill writes to it
// until it is full.
func fullTerminal(t *testing.T, stty, what string) (master *os.File, fill func() (written int)) {
	t.Helper()
	master, slave, err := openPTY()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close(); slave.Close() })
	c := exec.Command("stty", stty)
	c.Stdin = slave
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	fd, err := unix.Open(slave.Name(), unix.O_WRONLY|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return master, func() (written int) {
		for chunk := []byte(strings.Repeat(what, 1000)); ; {
			n, err := unix.Write(fd, chunk)
			switch {
			case err == unix.EAGAIN && len(chunk) == 1:
				return written
			case err == unix.EAGAIN:
				chunk = chunk[:1]
			case err != nil:
				t.Fatal(err)
			}
			written += max(n, 0)
		}
	}
}

// lateOutput is ptyOutput after the command has exited and the deadline passed.
func lateOutput(t *testing.T, master *os.File, conn *recorder) {
	t.Helper()
	s, _ := newTestGuest(t)
	exited := make(chan struct{})
	close(exited)
	if err := master.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.ptyOutput(conn, master, exited); err != nil {
		t.Fatal(err)
	}
}

// All that a terminal can hold is read past the deadline, although something
// has it open still.
func TestPTYOutputOfAFullTerminal(t *testing.T) {
	tabs := "tab3"
	if runtime.GOOS == "darwin" {
		tabs = "oxtabs"
	}
	for _, tc := range []struct{ stty, write, read string }{
		{"-opost", "x", "x"},
		{"onlcr", "\n", "\r\n"},
		{tabs, "\t", "        "},
	} {
		t.Run(tc.stty, func(t *testing.T) {
			master, fill := fullTerminal(t, tc.stty, tc.write)
			written := fill()
			conn := &recorder{written: func() {}}
			lateOutput(t, master, conn)
			if want := written * len(tc.read); conn.out != want {
				t.Errorf("%d bytes written, %d read, want %d", written, conn.out, want)
			}
		})
	}
}

// No more is read, even if what has it open writes faster than the client reads.
func TestPTYOutputOfATerminalThatStaysFull(t *testing.T) {
	master, fill := fullTerminal(t, "-opost", "x")
	fill()
	conn := &recorder{}
	conn.written = func() {
		if conn.out > 2*maxHeld {
			t.Fatal("it goes on")
		}
		fill()
	}
	lateOutput(t, master, conn)
	if conn.out < maxHeld {
		t.Errorf("%d bytes read: it wasn't full", conn.out)
	}
}

// Output that can't be read is never lost in silence.
func TestPTYSaysWhenOutputIsLost(t *testing.T) {
	s, _ := newTestGuest(t)
	dir, err := os.Open(t.TempDir()) // reads of it fail
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	lost := s.ptyOutput(&recorder{written: func() {}}, dir, make(chan struct{}))
	if lost == nil {
		t.Fatal("no error")
	}
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "kill -9 $$": 137} {
		err := exec.Command("/bin/sh", "-c", script).Run()
		if code, err := ptyEnd(err, nil); code != want || err != nil {
			t.Errorf("%s: %d, %v", script, code, err)
		}
		_, err = ptyEnd(err, lost)
		if err == nil || !strings.HasPrefix(err.Error(), "some of the output was lost: ") || !strings.HasSuffix(err.Error(), fmt.Sprint(" ", want)) {
			t.Errorf("%s: %v", script, err)
		}
	}
}

// However a session ends, the agent keeps nothing of it.
func TestPTYLeavesNothingOpen(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // it closes what is forgotten
	s, _ := newTestGuest(t)
	srv := httptest.NewServer(s.ControlHandler())
	defer srv.Close()
	var fds, routines int
	for i := range 6 {
		for _, sh := range []string{"exit 3", "trap '' HUP; sleep 600 & echo $!; exit 0", "trap '' HUP; yes & exit 0", "sleep 600"} {
			p := dialPTY(t, srv.URL, proto.PTYStartRequest{Shell: "echo on; " + sh})
			p.until("on\r\n")
			if sh != "sleep 600" {
				p.until("")
			}
			p.conn.Close()
			if pid, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(p.out.String(), "on\r\n"))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		waitFor(t, "the sessions to be over", func() bool { return s.inFlight.Load() == 0 })
		if i == 0 {
			waitFor(t, "the connections to be closed", func() bool {
				n := runtime.NumGoroutine()
				time.Sleep(50 * time.Millisecond)
				return n == runtime.NumGoroutine()
			})
			fds, routines = openFiles(t), runtime.NumGoroutine()
		}
	}
	waitFor(t, "the files to be closed", func() bool { return openFiles(t) <= fds })
	waitFor(t, "the goroutines to end", func() bool { return runtime.NumGoroutine() <= routines })
}

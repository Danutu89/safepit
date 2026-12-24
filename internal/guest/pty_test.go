//go:build linux || darwin

package guest

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

type ptySession struct {
	t    *testing.T
	conn io.ReadWriteCloser
	out  strings.Builder
	end  *ptywire.Frame
}

func startPTYSession(t *testing.T, s *Server, req proto.PTYStartRequest) *ptySession {
	t.Helper()
	srv := httptest.NewServer(s.ControlHandler())
	t.Cleanup(srv.Close)
	conn, err := ptywire.Dial(t.Context(), &http.Transport{}, srv.URL+"/v1/pty", nil, ptywire.Protocol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	f, err := ptywire.StartFrame(req)
	if err != nil {
		t.Fatal(err)
	}
	p := &ptySession{t: t, conn: conn}
	p.send(f)
	return p
}

func (p *ptySession) send(f ptywire.Frame) {
	p.t.Helper()
	if err := ptywire.Write(p.conn, f); err != nil {
		p.t.Fatal(err)
	}
}

func (p *ptySession) typed(s string) {
	p.t.Helper()
	p.send(ptywire.Frame{Type: ptywire.Stdin, Data: []byte(s)})
}

// until reads output until it has s, or the session ends when s is "".
func (p *ptySession) until(s string) {
	p.t.Helper()
	stop := time.AfterFunc(20*time.Second, func() { p.conn.Close() })
	defer stop.Stop()
	for s == "" || !strings.Contains(p.out.String(), s) {
		f, err := ptywire.Read(p.conn)
		if err != nil {
			p.t.Fatalf("waiting for %q after %q: %v", s, p.out.String(), err)
		}
		if f.Type == ptywire.Stdout {
			p.out.Write(f.Data)
			continue
		}
		p.end = &f
		if s != "" {
			p.t.Fatalf("ended with %d %q waiting for %q after %q", f.Type, f.Data, s, p.out.String())
		}
		return
	}
}

func (p *ptySession) wantExit(code int) {
	p.t.Helper()
	p.until("")
	if got, err := p.end.Code(); err != nil || got != code {
		p.t.Fatalf("ended with %d %q; want exit code %d (output %q)", p.end.Type, p.end.Data, code, p.out.String())
	}
}

func TestPTYEchoResizeAndExitCode(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Rows: 31, Cols: 97, Env: map[string]string{"A": "b c"},
		Shell: `test -t 0 && test -t 1 && test -t 2 && echo tty; stty size; echo "$TERM/$A"; read x; echo "got<$x>"; stty size; exit 7`})
	p.until("xterm-256color/b c")
	if out := p.out.String(); !strings.Contains(out, "tty\r\n31 97\r\n") {
		t.Errorf("output = %q", out)
	}
	p.send(ptywire.ResizeFrame(40, 120))
	p.typed("hello\n")
	p.until("got<hello>\r\n40 120")
	p.wantExit(7)
}

func TestPTYInterrupt(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `trap 'echo caught; exit 3' INT; echo ready; while :; do sleep 0.05; done`})
	p.until("ready")
	p.typed("\x03")
	p.wantExit(3)
	if !strings.Contains(p.out.String(), "caught") {
		t.Errorf("output = %q", p.out.String())
	}
}

func TestPTYDefaultShell(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Env: map[string]string{"PS1": "$ "}})
	p.typed("echo a$((40+2))b; exit 5\n")
	p.until("a42b")
	p.wantExit(5)
}

func TestPTYErrors(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Cmd: []string{"no-such-command"}})
	p.until("")
	if p.end.Type != ptywire.Error || !strings.Contains(string(p.end.Data), "no-such-command") {
		t.Errorf("ended with %d %q", p.end.Type, p.end.Data)
	}
	srv := httptest.NewServer(s.ControlHandler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/pty", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("without an upgrade: %s", resp.Status)
	}
}

// A lot of output arrives whole, the end included.
func TestPTYOutputIsComplete(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `i=0; while [ $i -lt 20000 ]; do echo line-$i; i=$((i+1)); done`})
	p.wantExit(0)
	if out := p.out.String(); strings.Count(out, "\n") != 20000 || !strings.HasSuffix(out, "line-19999\r\n") {
		t.Errorf("%d lines, ending in %q", strings.Count(out, "\n"), out[max(0, len(out)-40):])
	}
}

// A client that vanishes takes the command with it, one that ignores SIGHUP
// too, and leaves no zombie.
func TestPTYDisconnect(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `trap '' HUP; echo pid=$$.; while :; do sleep 0.05; done`})
	p.until(".\r\n")
	if n := s.inFlight.Load(); n != 1 {
		t.Errorf("%d requests in flight during the session", n)
	}
	s.mu.Lock()
	pid := 0
	for g := range s.ptys {
		pid = g.pid
	}
	s.mu.Unlock()
	if pid == 0 {
		t.Fatal("the session is not known")
	}
	p.conn.Close()
	deadline := time.Now().Add(15 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || s.inFlight.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still there (in flight: %d)", pid, s.inFlight.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ptys) != 0 {
		t.Errorf("%d sessions left", len(s.ptys))
	}
}

func TestPTYClose(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `echo on; sleep 100`})
	p.until("on")
	s.Close()
	p.wantExit(137)
}

// Input nobody reads does not hide that the client is gone.
func TestPTYDisconnectWithUnreadInput(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `stty raw -echo; echo on; exec sleep 100`})
	p.until("on")
	go func() {
		for range 64 {
			if ptywire.Write(p.conn, ptywire.Frame{Type: ptywire.Stdin, Data: make([]byte, 4096)}) != nil {
				return
			}
		}
	}()
	time.Sleep(200 * time.Millisecond)
	p.conn.Close()
	deadline := time.Now().Add(30 * time.Second)
	for s.inFlight.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the session is still there")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPTYUserIsRefused(t *testing.T) {
	s, _ := newTestGuest(t)
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: "id", User: "root"})
	p.until("")
	if p.end.Type != ptywire.Error || !strings.Contains(string(p.end.Data), "user is not supported here") {
		t.Errorf("ended with %d %q", p.end.Type, p.end.Data)
	}
}

func TestPTYAsAnotherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	daemon, err := user.Lookup("daemon")
	if err != nil {
		t.Skip(err)
	}
	s, err := New(Config{Root: "/", Workdir: t.TempDir(), StateDir: t.TempDir(), SwitchUser: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// The terminal is the user's by name too, and is the controlling one.
	p := startPTYSession(t, s, proto.PTYStartRequest{User: "daemon",
		Shell: `echo "$(id -u) $HOME $USER $PWD"; echo named > "$(tty)"; echo controlling > /dev/tty; exit 5`})
	p.wantExit(5)
	want := daemon.Uid + " " + daemon.HomeDir + " daemon " + daemon.HomeDir + "\r\nnamed\r\ncontrolling\r\n"
	if got := p.out.String(); got != want {
		t.Errorf("output %q, want %q", got, want)
	}

	p = startPTYSession(t, s, proto.PTYStartRequest{User: "daemon"})
	p.typed("echo shell-$(id -u)-$((40+2)); exit 6\n")
	p.wantExit(6)
	if want := "shell-" + daemon.Uid + "-42"; !strings.Contains(p.out.String(), want) {
		t.Errorf("login shell: %q, want %q in it", p.out.String(), want)
	}
}

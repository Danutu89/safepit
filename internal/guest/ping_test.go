//go:build linux || darwin

package guest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

// breakable is a connection that can die as a fork on gVisor leaves the ones of
// its source: a write fails, a read waits for ever.
type breakable struct {
	net.Conn
	dead   chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (c *breakable) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	select {
	case <-c.dead:
		<-c.closed
		return 0, net.ErrClosed
	default:
		return n, err
	}
}

func (c *breakable) Write(p []byte) (int, error) {
	select {
	case <-c.dead:
		return 0, syscall.EPIPE
	default:
		return c.Conn.Write(p)
	}
}

func (c *breakable) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type breakableListener struct {
	net.Listener
	dead chan struct{}
}

func (l breakableListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &breakable{Conn: c, dead: l.dead, closed: make(chan struct{})}, nil
}

// breakableGuest serves s; cut kills the connections it has.
func breakableGuest(t *testing.T, s *Server) (url string, cut func()) {
	srv := httptest.NewUnstartedServer(s.ControlHandler())
	dead := make(chan struct{})
	srv.Listener = breakableListener{srv.Listener, dead}
	srv.Start()
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv.URL, func() { close(dead) }
}

func exists(path string) func() bool {
	return func() bool { _, err := os.Stat(path); return err == nil }
}

// A quiet terminal whose connection died without a word gets its SIGHUP, and
// doesn't keep the sandbox awake.
func TestPTYDeadConnection(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 20 * time.Millisecond
	url, cut := breakableGuest(t, s)
	hup := filepath.Join(t.TempDir(), "hup")
	p := dialPTY(t, url, proto.PTYStartRequest{Env: map[string]string{"HUP": hup},
		Shell: `trap 'echo > "$HUP"; exit' HUP; echo ready; while :; do sleep 0.05; done`})
	p.until("ready")
	cut()
	waitFor(t, "the session ends", func() bool { return s.inFlight.Load() == 0 })
	if !exists(hup)() {
		t.Error("the command got no SIGHUP")
	}
}

// A quiet command whose connection died is stopped, as by a client that left.
func TestExecStreamDeadConnection(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 20 * time.Millisecond
	url, cut := breakableGuest(t, s)
	pidFile := filepath.Join(t.TempDir(), "pid")
	resp := postStream(t, url, `echo $$ > `+pidFile+`.tmp; mv `+pidFile+`.tmp `+pidFile+`; exec sleep 100`)
	defer resp.Body.Close()
	waitFor(t, "the command starts", exists(pidFile))
	cut()
	waitFor(t, "the request ends", func() bool { return s.inFlight.Load() == 0 })
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("the command still runs (%v)", err)
	}
}

// Pings neither count as activity nor end a session where nothing happens, and
// don't get into its output.
func TestPTYPingsAreNoActivity(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 10 * time.Millisecond
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `stty -echo; echo ready; read x; echo "got<$x>"; exit 7`})
	p.until("ready\r\n")
	last := s.lastActivity.Load()
	for range 5 {
		f, err := ptywire.Read(p.conn)
		if err != nil || f.Type != ptywire.Stdout || len(f.Data) != 0 {
			t.Fatalf("a quiet session sent %d %q, %v", f.Type, f.Data, err)
		}
	}
	if got := s.lastActivity.Load(); got != last {
		t.Error("a ping counted as activity")
	}
	p.typed("hello\n")
	p.wantExit(7)
	if out := p.out.String(); out != "ready\r\ngot<hello>\r\n" {
		t.Errorf("output = %q", out)
	}
	if b, err := io.ReadAll(p.conn); len(b) != 0 || err != nil {
		t.Errorf("after the exit frame: %q, %v", b, err)
	}
}

func TestExecStreamPingsAreNoActivity(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 10 * time.Millisecond
	srv := httptest.NewServer(s.ControlHandler())
	defer srv.Close()
	goOn := filepath.Join(t.TempDir(), "go")
	resp := postStream(t, srv.URL, `until [ -e `+goOn+` ]; do sleep 0.02; done; echo after; exit 7`)
	defer resp.Body.Close()
	last := s.lastActivity.Load()
	r := bufio.NewReader(resp.Body)
	for range 5 {
		ping, err := r.ReadString('\n')
		end, err2 := r.ReadString('\n')
		if ping != ": ping\n" || end != "\n" {
			t.Fatalf("a quiet command sent %q %q, %v, %v", ping, end, err, err2)
		}
	}
	if got := s.lastActivity.Load(); got != last {
		t.Error("a ping counted as activity")
	}
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(rest), "event: exit\ndata: {\"type\":\"exit\",\"exit_code\":7}\n\n") {
		t.Errorf("the stream ends in %q", rest)
	}
	var evs []proto.ExecEvent
	if err := ReadSSE(strings.NewReader(string(rest)), func(ev proto.ExecEvent) { evs = append(evs, ev) }); err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Data != "after\n" || evs[1].ExitCode != 7 {
		t.Errorf("events = %+v", evs)
	}
}

// Pings fall between the frames of a busy terminal, not into them.
func TestPTYPingsAmongOutput(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 50 * time.Microsecond
	p := startPTYSession(t, s, proto.PTYStartRequest{Shell: `i=0; while [ $i -lt 5000 ]; do echo line-$i; i=$((i+1)); done; exit 3`})
	p.wantExit(3)
	if out := p.out.String(); strings.Count(out, "\n") != 5000 || !strings.HasSuffix(out, "line-4999\r\n") {
		t.Errorf("%d lines, ending in %q", strings.Count(out, "\n"), out[max(0, len(out)-40):])
	}
}

func TestExecStreamPingsAmongOutput(t *testing.T) {
	s, c := newTestGuest(t)
	s.pingEvery = 50 * time.Microsecond
	var out strings.Builder
	code, err := c.ExecStream(t.Context(), proto.ExecRequest{Shell: `i=0; while [ $i -lt 5000 ]; do echo line-$i; i=$((i+1)); done; exit 3`},
		func(ev proto.ExecEvent) { out.WriteString(ev.Data) })
	if err != nil || code != 3 {
		t.Fatalf("exit code %d, %v", code, err)
	}
	if strings.Count(out.String(), "\n") != 5000 || !strings.HasSuffix(out.String(), "line-4999\n") {
		t.Errorf("%d lines", strings.Count(out.String(), "\n"))
	}
}

// writes counts the calls of Write, those that wait included.
type writes struct {
	net.Conn
	n *atomic.Int64
}

func (c writes) Write(p []byte) (int, error) {
	c.n.Add(1)
	return c.Conn.Write(p)
}

// While a client doesn't read, one ping waits for it and no other is added;
// the session goes on once it reads, and ends if it leaves instead.
func TestPTYPingWaitsForASlowClient(t *testing.T) {
	for _, leaves := range []bool{false, true} {
		s, _ := newTestGuest(t)
		s.pingEvery = 5 * time.Millisecond
		guest, client := net.Pipe() // no buffer: a write waits for its reader
		defer client.Close()
		var n atomic.Int64
		conn := &ptyConn{ReadWriteCloser: writes{guest, &n}}
		type result struct {
			code int
			err  error
		}
		ended := make(chan result, 1)
		go func() {
			code, err := s.runPTY(conn)
			ended <- result{code, err}
			guest.Close()
		}()
		p := &ptySession{t: t, conn: client}
		f, err := ptywire.StartFrame(proto.PTYStartRequest{Shell: `stty -echo; echo ready; read x; echo "got<$x>"; exit 7`})
		if err != nil {
			t.Fatal(err)
		}
		p.send(f)
		p.until("ready\r\n")
		waitFor(t, "a ping waits", func() bool { before := n.Load(); time.Sleep(50 * time.Millisecond); return n.Load() == before })
		before := n.Load()
		time.Sleep(40 * s.pingEvery)
		if got := n.Load(); got != before {
			t.Errorf("%d more writes while one waits", got-before)
		}
		if leaves {
			client.Close()
		} else {
			p.typed("hello\n")
			for !strings.Contains(p.out.String(), "got<hello>\r\n") {
				f, err := ptywire.Read(client)
				if err != nil {
					t.Fatal(err)
				}
				p.out.Write(f.Data)
			}
			go io.Copy(io.Discard, client)
		}
		select {
		case r := <-ended:
			if !leaves && (r.code != 7 || r.err != nil) {
				t.Errorf("ended with %d, %v; want 7", r.code, r.err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("the session is still there (the client left: %v)", leaves)
		}
	}
}

// dialPTY is startPTYSession for a server that is there already.
func dialPTY(t *testing.T, url string, req proto.PTYStartRequest) *ptySession {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return ptyOver(t, conn, req)
}

func ptyOver(t *testing.T, conn net.Conn, req proto.PTYStartRequest) *ptySession {
	t.Helper()
	t.Cleanup(func() { conn.Close() })
	if _, err := io.WriteString(conn, "POST /v1/pty HTTP/1.1\r\nHost: guest\r\nConnection: Upgrade\r\nUpgrade: "+ptywire.Protocol+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("%v, %v", resp, err)
	}
	f, err := ptywire.StartFrame(req)
	if err != nil {
		t.Fatal(err)
	}
	p := &ptySession{t: t, conn: struct {
		io.Reader
		io.WriteCloser
	}{r, conn}}
	p.send(f)
	return p
}

func postStream(t *testing.T, url, shell string) *http.Response {
	t.Helper()
	body, err := json.Marshal(proto.ExecRequest{Shell: shell})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/exec", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

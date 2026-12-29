package gateway

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// streamServer is a gateway with a sandbox whose guest takes terminals and
// tunnels: guest has the connection until it returns, unless answer answered
// the request in its place.
type streamServer struct {
	*testServer
	url    string
	answer func(w http.ResponseWriter, r *http.Request) bool
	guest  func(io.ReadWriteCloser)
}

func newStreamServer(t *testing.T) *streamServer {
	t.Helper()
	s := &streamServer{testServer: newTestServer(t, store.NewMemory(), nil)}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.answer != nil && s.answer(w, r) {
			return
		}
		c, err := ptywire.Upgrade(w, r, r.Header.Get("Upgrade"))
		if err != nil {
			t.Errorf("the guest can't take the connection: %v", err)
			return
		}
		defer c.Close()
		s.guest(c)
	}))
	s.addSandbox("sb1", "a")
	s.url = serveNode(t, s.Handler())
	return s
}

const (
	ptyPath = "/v1/sandboxes/sb1/pty"
	tcpPath = "/v1/sandboxes/sb1/tunnel/5432"
)

func (s *streamServer) dial(path string) (*ws.Conn, error) {
	s.t.Helper()
	c, err := ws.Dial(s.t.Context(), http.DefaultTransport, s.url+path, http.Header{"Authorization": {"Bearer " + s.keys["a"]}}, 1<<20)
	if err == nil {
		s.t.Cleanup(func() { c.Close(ws.CloseNormal, "") })
	}
	return c, err
}

func (s *streamServer) mustDial(path string) *ws.Conn {
	s.t.Helper()
	c, err := s.dial(path)
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

// readFrame gives the next frame a client gets, or how its connection ended.
func readFrame(t *testing.T, c *ws.Conn) (ptywire.Frame, *ws.CloseError) {
	t.Helper()
	type read struct {
		b   []byte
		err error
	}
	done := make(chan read, 1)
	go func() { b, _, err := c.Read(); done <- read{b, err} }()
	select {
	case r := <-done:
		var bye *ws.CloseError
		if errors.As(r.err, &bye) {
			return ptywire.Frame{}, bye
		}
		if r.err != nil {
			t.Fatalf("the connection broke without a reason: %v", r.err)
		}
		f, err := ptywire.Parse(r.b)
		if err != nil {
			t.Fatal(err)
		}
		return f, nil
	case <-time.After(10 * time.Second):
		t.Fatal("nothing came")
		return ptywire.Frame{}, nil
	}
}

func wantEnd(t *testing.T, c *ws.Conn, code int, why string) {
	t.Helper()
	f, bye := readFrame(t, c)
	if bye == nil {
		t.Fatalf("got frame %#x %q, want the end", f.Type, f.Data)
	}
	if bye.Code != code || !strings.Contains(bye.Reason, why) {
		t.Fatalf("closed with %d %q, want %d %q", bye.Code, bye.Reason, code, why)
	}
}

// drain reads frames until the other side is gone, and says so on gone.
func drain(c io.Reader, gone chan<- []byte) {
	var types []byte
	for {
		f, err := ptywire.Read(c)
		if err != nil {
			gone <- types
			return
		}
		types = append(types, f.Type)
	}
}

func wantGone(t *testing.T, gone <-chan []byte, types ...byte) {
	t.Helper()
	select {
	case got := <-gone:
		if string(got) != string(types) {
			t.Errorf("the guest got frames %v, want %v", got, types)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the guest's connection is still open")
	}
}

func TestPTYSession(t *testing.T) {
	s := newStreamServer(t)
	s.guest = func(c io.ReadWriteCloser) {
		start, err := ptywire.Read(c)
		if err != nil || start.Type != ptywire.Start || !strings.Contains(string(start.Data), `"bash"`) {
			t.Errorf("the guest was started with %+v %v", start, err)
		}
		in, _ := ptywire.Read(c)
		_ = ptywire.Write(c, ptywire.Frame{Type: ptywire.Stdout, Data: in.Data})
		size, _ := ptywire.Read(c)
		if rows, cols, err := size.Size(); err != nil || rows != 40 || cols != 100 {
			t.Errorf("resized to %d×%d %v", rows, cols, err)
		}
		_ = ptywire.Write(c, ptywire.ExitFrame(3))
	}
	c := s.mustDial(ptyPath)
	_ = c.WriteText([]byte(`{"cmd":["bash"]}`))
	_ = c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdin, Data: []byte("ls\n")}))
	_ = c.Write(ptywire.Append(nil, ptywire.ResizeFrame(40, 100)))
	if f, bye := readFrame(t, c); bye != nil || f.Type != ptywire.Stdout || string(f.Data) != "ls\n" {
		t.Fatalf("%+v %v", f, bye)
	}
	f, bye := readFrame(t, c)
	if code, err := f.Code(); bye != nil || err != nil || code != 3 {
		t.Fatalf("exit %d %v %v", code, err, bye)
	}
	wantEnd(t, c, ws.CloseNormal, "")
}

// A client that breaks the protocol is told what it did, and its command ends
// without having seen any of it.
func TestPTYClientBreaksTheProtocol(t *testing.T) {
	start := func(c *ws.Conn) { _ = c.WriteText([]byte(`{}`)) }
	for _, tc := range []struct {
		name, why string
		send      func(c *ws.Conn)
		seen      []byte
	}{
		{"starts with bytes", "the first message must be the JSON", func(c *ws.Conn) { _ = c.Write([]byte(`{}`)) }, nil},
		{"starts with no JSON", "the first message must be the JSON", func(c *ws.Conn) { _ = c.WriteText([]byte("ls")) }, nil},
		{"text later", "only the first message is text", func(c *ws.Conn) { start(c); start(c) }, []byte{ptywire.Start}},
		{"not a frame", "not a frame of a client", func(c *ws.Conn) { start(c); _ = c.Write([]byte("ls")) }, []byte{ptywire.Start}},
		{"a frame of the guest", "not a frame of a client", func(c *ws.Conn) { start(c); _ = c.Write(ptywire.Append(nil, ptywire.ExitFrame(0))) }, []byte{ptywire.Start}},
		{"a second start", "not a frame of a client", func(c *ws.Conn) {
			start(c)
			_ = c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.Start, Data: []byte(`{}`)}))
		}, []byte{ptywire.Start}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStreamServer(t)
			gone := make(chan []byte, 1)
			s.guest = func(c io.ReadWriteCloser) { drain(c, gone) }
			c := s.mustDial(ptyPath)
			tc.send(c)
			wantGone(t, gone, tc.seen...)
			wantEnd(t, c, ws.CloseProtocol, tc.why)
		})
	}
}

// A terminal whose client leaves, before or after the start, doesn't stay.
func TestPTYEndsWithItsClient(t *testing.T) {
	for _, started := range []bool{false, true} {
		s := newStreamServer(t)
		gone := make(chan []byte, 1)
		s.guest = func(c io.ReadWriteCloser) { drain(c, gone) }
		c := s.mustDial(ptyPath)
		var seen []byte
		if started {
			_ = c.WriteText([]byte(`{}`))
			seen = []byte{ptywire.Start}
		}
		c.Close(ws.CloseNormal, "")
		wantGone(t, gone, seen...)
	}
}

func TestTunnelClientBreaksTheProtocol(t *testing.T) {
	end := ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPEnd})
	data := ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPData, Data: []byte("x")})
	for _, tc := range []struct {
		name, why string
		send      func(c *ws.Conn)
		seen      []byte
	}{
		{"text", "binary messages only", func(c *ws.Conn) { _ = c.WriteText([]byte("hi")) }, nil},
		{"not a frame", "not a frame of a tunnel's client", func(c *ws.Conn) { _ = c.Write([]byte("hi")) }, nil},
		{"of the guest", "not a frame of a tunnel's client", func(c *ws.Conn) { _ = c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPPing})) }, nil},
		{"after its end", "not a frame of a tunnel's client", func(c *ws.Conn) { _ = c.Write(end); _ = c.Write(data) }, []byte{ptywire.TCPEnd}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStreamServer(t)
			gone := make(chan []byte, 1)
			s.guest = func(c io.ReadWriteCloser) { drain(c, gone) }
			c := s.mustDial(tcpPath)
			tc.send(c)
			wantGone(t, gone, tc.seen...)
			wantEnd(t, c, ws.CloseProtocol, tc.why)
		})
	}
}

// What the guest does decides how the client's connection ends: a program that
// waits for more must not take a broken tunnel for the end of the data.
func TestTunnelEndsAsTheGuestDid(t *testing.T) {
	for _, tc := range []struct {
		name  string
		guest func(c io.ReadWriteCloser)
		first byte // the frame before the end; 0 = none
		code  int
		why   string
	}{
		{"lost", func(io.ReadWriteCloser) {}, 0, ws.CloseInternal, "was lost"},
		{"half closed, then lost", func(c io.ReadWriteCloser) { _ = ptywire.Write(c, ptywire.Frame{Type: ptywire.TCPEnd}) }, ptywire.TCPEnd, ws.CloseInternal, "was lost"},
		{"refused", func(c io.ReadWriteCloser) {
			_ = ptywire.Write(c, ptywire.Frame{Type: ptywire.TCPError, Data: []byte("connection refused")})
		}, ptywire.TCPError, ws.CloseNormal, ""},
		{"of a terminal", func(c io.ReadWriteCloser) { _ = ptywire.Write(c, ptywire.ExitFrame(0)) }, 0, ws.CloseInternal, "broke the protocol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStreamServer(t)
			s.guest = tc.guest
			c := s.mustDial(tcpPath)
			if tc.first != 0 {
				if f, bye := readFrame(t, c); bye != nil || f.Type != tc.first {
					t.Fatalf("%+v %v, want a frame %#x", f, bye, tc.first)
				}
			}
			wantEnd(t, c, tc.code, tc.why)
		})
	}
}

// Before the session starts, whatever is wrong is an ordinary answer. That of
// the node about the gateway's token isn't about the client's key.
func TestStreamRefusals(t *testing.T) {
	for path, old := range map[string]string{ptyPath: "no terminals", tcpPath: "no TCP tunnels"} {
		s := newStreamServer(t)
		s.want(http.StatusUpgradeRequired, "a", "GET", path, "")
		s.want(404, "b", "GET", path, "")
		for _, tc := range []struct {
			name   string
			code   int
			want   int
			body   any
			text   string
			secret string
		}{
			{"the guest's own error", 409, 409, proto.Error{Error: "too many sessions"}, "too many sessions", ""},
			{"the node's token", 401, 502, proto.Error{Error: "bad token node-token-1"}, "node unreachable", "node-token-1"},
			{"nothing readable", 500, 502, "oops 10.9.8.7", "node unreachable", "10.9.8.7"},
			{"an old guest", 404, 501, "page not found", old, ""},
			{"an old guest", 405, 501, "no", old, ""},
		} {
			s.answer = func(w http.ResponseWriter, _ *http.Request) bool { writeJSON(w, tc.code, tc.body); return true }
			_, err := s.dial(path)
			var se *ws.StatusError
			if !errors.As(err, &se) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			b, _ := io.ReadAll(se.Response.Body)
			se.Response.Body.Close()
			if got := string(b); se.Response.StatusCode != tc.want || !strings.Contains(got, tc.text) || tc.secret != "" && strings.Contains(got, tc.secret) {
				t.Errorf("%s, %s: %d %s, want %d", path, tc.name, se.Response.StatusCode, b, tc.want)
			}
		}
		s.nodes.put(newNodeConn("n1", "tok", "http://127.0.0.1:1"))
		if _, err := s.dial(path); err == nil || !strings.Contains(err.Error(), "502") {
			t.Errorf("%s: no node: %v", path, err)
		}
	}
	s := newStreamServer(t)
	for _, port := range []string{"0", "65536", "x"} {
		s.want(400, "a", "GET", "/v1/sandboxes/sb1/tunnel/"+port, "")
	}
}

// A tunnel outlives a store that doesn't answer, and ends when the key is revoked.
func TestTunnelKeyCheck(t *testing.T) {
	st := newBadStore()
	s := newTestServer(t, st, func(c *Config) { c.TunnelKeyCheck = 10 * time.Millisecond })
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ptywire.Upgrade(w, r, ptywire.TCPProtocol)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		for { // an echo
			f, err := ptywire.Read(c)
			if err != nil || ptywire.Write(c, f) != nil {
				return
			}
		}
	}))
	s.addSandbox("sb1", "a")
	c := (&streamServer{testServer: s, url: serveNode(t, s.Handler())}).mustDial(tcpPath)
	st.breaks("LookupAPIKey", 1)
	eventually(t, "a few checks fail", func() bool { return st.called("LookupAPIKey") >= 3 })
	_ = c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPData, Data: []byte("still here")}))
	if f, bye := readFrame(t, c); bye != nil || string(f.Data) != "still here" {
		t.Fatalf("%+v %v", f, bye)
	}
	st.mend()
	if err := st.RevokeAPIKey(t.Context(), s.keyID("a"), time.Now()); err != nil {
		t.Fatal(err)
	}
	wantEnd(t, c, ws.ClosePolicy, "the API key was revoked")
}

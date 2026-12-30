package gateway

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
)

// rawClient is a terminal's client that answers pings only when told to.
type rawClient struct {
	t testing.TB
	c net.Conn
	r *bufio.Reader

	output int    // bytes of messages, as the window counts them
	ping   []byte // the last one
	code   int    // of the end of the program, once last is set
	last   bool
	bye    bool // a close frame came
}

func (s *streamServer) rawTerminal() *rawClient {
	s.t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(s.url, "http://"))
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { c.Close() })
	_, _ = io.WriteString(c, "GET "+ptyPath+" HTTP/1.1\r\nHost: gateway\r\nAuthorization: Bearer "+s.keys["a"]+
		"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==\r\n\r\n")
	r := &rawClient{t: s.t, c: c, r: bufio.NewReader(c)}
	resp, err := http.ReadResponse(r.r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		s.t.Fatalf("%+v %v", resp, err)
	}
	r.send(0x1, []byte(`{}`))
	return r
}

// send writes a frame with a mask of zeros.
func (r *rawClient) send(op byte, p []byte) {
	b := append([]byte{0x80 | op, 0x80 | byte(len(p)), 0, 0, 0, 0}, p...)
	if _, err := r.c.Write(b); err != nil {
		r.t.Error(err)
	}
}

// pong answers the last ping, if it has no answer yet.
func (r *rawClient) pong() {
	if r.ping != nil {
		r.send(0xA, r.ping)
		r.ping = nil
	}
}

// next reads one frame, or is false when none comes for so long.
func (r *rawClient) next(wait time.Duration) bool {
	r.t.Helper()
	_ = r.c.SetReadDeadline(time.Now().Add(wait))
	if _, err := r.r.Peek(1); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false
		}
		r.t.Fatalf("after %d bytes of output: %v", r.output, err)
	}
	_ = r.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var h [8]byte
	read := func(b []byte) {
		if _, err := io.ReadFull(r.r, b); err != nil {
			r.t.Fatalf("after %d bytes of output: %v", r.output, err)
		}
	}
	read(h[:2])
	op, n := h[0]&0xF, uint64(h[1])
	switch n {
	case 126:
		read(h[:2])
		n = uint64(binary.BigEndian.Uint16(h[:]))
	case 127:
		read(h[:])
		n = binary.BigEndian.Uint64(h[:])
	}
	p := make([]byte, n)
	read(p)
	switch op {
	case 0x2:
		r.output += len(p)
		if f, err := ptywire.Parse(p); err != nil {
			r.t.Fatal(err)
		} else if f.Type == ptywire.Exit {
			r.code, _ = f.Code()
			r.last = true
		}
	case 0x8:
		r.bye = true
	case 0x9:
		r.ping = p
	}
	return true
}

const (
	testFrame  = 1000 // of output
	testFrames = 2000
	testOutput = testFrames*(testFrame+5) + 9 // with the last frame
)

// aProgram writes testFrames and exits with 3.
func aProgram(c io.ReadWriteCloser) {
	_, _ = ptywire.Read(c)
	gone := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, c); close(gone) }()
	defer func() { <-gone }() // to close with input unread would reset the connection
	for range testFrames {
		if ptywire.Write(c, ptywire.Frame{Type: ptywire.Stdout, Data: make([]byte, testFrame)}) != nil {
			return
		}
	}
	_ = ptywire.Write(c, ptywire.ExitFrame(3))
}

func setPTYDeaf(t *testing.T, d time.Duration) {
	old := ptyDeaf
	ptyDeaf = d
	t.Cleanup(func() { ptyDeaf = old })
}

func (r *rawClient) wantEnd() {
	r.t.Helper()
	for !r.last {
		if !r.next(10 * time.Second) {
			r.t.Fatalf("stuck after %d bytes of output", r.output)
		}
	}
	if r.output != testOutput || r.code != 3 {
		r.t.Fatalf("%d bytes of output, want %d; exit code %d", r.output, testOutput, r.code)
	}
}

// Output doesn't run ahead of a client: what waits on the way to it is shown
// before what comes after a Ctrl-C.
func TestPTYOutputWaitsForItsClient(t *testing.T) {
	setPTYDeaf(t, time.Hour)
	s := newStreamServer(t)
	s.guest = aProgram
	c := s.rawTerminal()
	for c.ping == nil {
		c.next(10 * time.Second)
	}
	c.pong()
	// Output may come before the first pong is there.
	for c.next(300 * time.Millisecond) {
	}
	for range 3 {
		if c.last {
			t.Fatal("all of the output came without an answer")
		}
		before := c.output
		time.Sleep(200 * time.Millisecond) // a slow client
		c.pong()
		for c.next(300 * time.Millisecond) {
		}
		if got := c.output - before; got == 0 || got > ptyLeast+testFrame+5 {
			t.Fatalf("%d bytes came after an answer, want some and at most %d", got, ptyLeast)
		}
	}
	for !c.last {
		c.pong()
		if !c.next(10 * time.Second) {
			t.Fatalf("stuck after %d bytes", c.output)
		}
	}
	c.wantEnd()
}

// A client that never answers a ping, or a proxy that keeps them to itself,
// gets everything at once.
func TestPTYClientWithoutPongs(t *testing.T) {
	setPTYDeaf(t, time.Hour)
	s := newStreamServer(t)
	s.guest = aProgram
	c := s.rawTerminal()
	c.wantEnd()
	for !c.bye {
		if !c.next(10 * time.Second) {
			t.Fatal("the connection stays open")
		}
	}
}

// One that stops answering is held up once, also while somebody types.
func TestPTYClientStopsAnswering(t *testing.T) {
	setPTYDeaf(t, 200*time.Millisecond)
	s := newStreamServer(t)
	s.guest = aProgram
	c := s.rawTerminal()
	for c.ping == nil {
		c.next(10 * time.Second)
	}
	c.pong()
	stop, typed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(typed)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				c.send(0x2, ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdin, Data: []byte("x")}))
			}
		}
	}()
	for start := time.Now(); c.output < testOutput/2; {
		if !c.next(10*time.Second) || time.Since(start) > 5*time.Second {
			t.Errorf("held up after %d bytes", c.output)
			break
		}
	}
	close(stop)
	<-typed
	c.wantEnd()
}

// What somebody types lets some output through, and must not put off the end of
// the limit each time.
func TestPTYTypingDoesNotRenewTheLimit(t *testing.T) {
	const deaf = 200 * time.Millisecond
	w := newPTYWindow(&ws.Conn{})
	w.sent, w.limit, w.trip = 2*ptyLeast, ptyLeast, time.Millisecond
	w.pings = []ptyPinged{{at: time.Now(), sent: w.sent}}
	start := time.Now()
	for {
		w.typing(false, 1)
		time.AfterFunc(10*time.Millisecond, func() { w.typing(true, 1) }) // until wait has seen it
		if !w.wait(deaf, w.open) {
			break
		}
		if time.Since(start) > 20*deaf {
			t.Fatal("the client doesn't answer, and is still waited for")
		}
	}
	if d := time.Since(start); d < deaf {
		t.Errorf("waited only %v", d)
	}
}

// The end of the output arrives although the client still answers pings when
// the program is over.
func TestPTYLastOutputIsRead(t *testing.T) {
	s := newStreamServer(t)
	s.guest = aProgram
	c := s.rawTerminal()
	answered := 0
	for !c.last {
		if !c.next(10 * time.Second) {
			t.Fatalf("stuck after %d bytes", c.output)
		}
		if c.ping != nil {
			time.Sleep(5 * time.Millisecond) // the link is slow
			c.pong()
			answered++
		}
	}
	c.wantEnd()
	for !c.bye {
		if !c.next(10 * time.Second) {
			t.Fatal("the connection stays open")
		}
	}
	if answered < 10 {
		t.Errorf("only %d pings", answered)
	}
}

// A client that doesn't answer any more keeps its connection for a while after
// the end, and nothing of the sandbox.
func TestPTYEndLetsGoOfTheSandbox(t *testing.T) {
	s := newStreamServer(t)
	gone := make(chan []byte, 1)
	s.guest = func(c io.ReadWriteCloser) {
		_, _ = ptywire.Read(c)
		for range 40 {
			_ = ptywire.Write(c, ptywire.Frame{Type: ptywire.Stdout, Data: make([]byte, testFrame)})
		}
		_ = ptywire.Write(c, ptywire.ExitFrame(3))
		drain(c, gone)
	}
	c := s.rawTerminal()
	for c.ping == nil {
		c.next(10 * time.Second)
	}
	c.pong()
	for !c.last {
		if !c.next(10 * time.Second) {
			t.Fatal("no end")
		}
	}
	wantGone(t, gone)
	for !c.bye && c.next(300*time.Millisecond) {
	}
	if c.ping == nil || c.bye {
		t.Fatal("the connection doesn't wait for the last pong")
	}
	c.pong()
	if !c.next(10*time.Second) || !c.bye {
		t.Fatal("no goodbye after the last pong")
	}
}

// A program that takes input only as fast as its output leaves: the answers of
// the client wait behind the input, for which the output must not wait.
func TestPTYOutputGoesOnBehindInput(t *testing.T) {
	setPTYDeaf(t, time.Hour)
	s := newStreamServer(t)
	const frames = 400
	s.guest = func(c io.ReadWriteCloser) {
		_, _ = ptywire.Read(c)
		for range frames {
			f, err := ptywire.Read(c)
			if err != nil {
				return
			}
			for range 2 { // an echo, and what the program makes of it
				_ = ptywire.Write(c, ptywire.Frame{Type: ptywire.Stdout, Data: f.Data})
			}
		}
		_ = ptywire.Write(c, ptywire.ExitFrame(0))
	}
	c := s.mustDial(ptyPath)
	_ = c.WriteText([]byte(`{}`))
	typed := ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdin, Data: bytes.Repeat([]byte("x"), 32<<10)})
	go func() {
		for range frames {
			if c.Write(typed) != nil {
				return
			}
		}
	}()
	got := 0
	for {
		f, bye := readFrame(t, c)
		if bye != nil {
			t.Fatal(bye)
		}
		if f.Type == ptywire.Exit {
			break
		}
		got += len(f.Data)
	}
	if want := 2 * frames * 32 << 10; got != want {
		t.Errorf("%d bytes of output, want %d", got, want)
	}
}

// The limit follows the link: a far one that is fast is not held to the least.
func TestPTYWindowFollowsTheLink(t *testing.T) {
	for _, tc := range []struct {
		name       string
		trip, took time.Duration // the shortest, and that of the last answer
		read, want int64
	}{
		{"far and fast", 200 * time.Millisecond, 200 * time.Millisecond, 4 << 20, 6 << 20},
		{"20 Mbit/s, settled", 100 * time.Millisecond, 200 * time.Millisecond, 500e3, 500e3},
		{"20 Mbit/s, with too much on the way", 100 * time.Millisecond, 400 * time.Millisecond, 1e6, 500e3},
		{"slow", 200 * time.Millisecond, 2 * time.Second, 250e3, ptyLeast},
		{"nothing yet", 0, 100 * time.Millisecond, 0, ptyLeast},
	} {
		w := newPTYWindow(&ws.Conn{})
		w.trip, w.sent = tc.trip, tc.read
		w.pings = []ptyPinged{{at: time.Now().Add(-tc.took), sent: tc.read}}
		w.pong(binary.BigEndian.AppendUint64(nil, uint64(tc.read)))
		if d := w.limit - tc.want; d > 0 || d < -tc.want/10 {
			t.Errorf("%s: limit %d, want about %d", tc.name, w.limit, tc.want)
		}
		if w.read != tc.read || len(w.pings) != 0 {
			t.Errorf("%s: read %d, %d pings left", tc.name, w.read, len(w.pings))
		}
	}
}

package guest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

func tunnelServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, err := New(Config{Root: t.TempDir(), PreviewHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.ControlHandler())
	t.Cleanup(srv.Close)
	return s, srv.URL
}

// listen serves one connection with fn.
func listen(t *testing.T, fn func(c *net.TCPConn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		fn(c.(*net.TCPConn))
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func dialTCP(t *testing.T, base string, port string) io.ReadWriteCloser {
	t.Helper()
	conn, err := ptywire.Dial(t.Context(), &http.Transport{}, base+"/v1/tcp/"+port, nil, ptywire.TCPProtocol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// readTCP reads the guest's frames until TCPEnd and returns the data.
func readTCP(t *testing.T, conn io.Reader) []byte {
	t.Helper()
	var got []byte
	for {
		f, err := ptywire.Read(conn)
		if err != nil {
			t.Fatalf("after %d bytes: %v", len(got), err)
		}
		switch f.Type {
		case ptywire.TCPData:
			got = append(got, f.Data...)
		case ptywire.TCPEnd:
			return got
		default:
			t.Fatalf("frame %#x %q", f.Type, f.Data)
		}
	}
}

func sendTCP(t *testing.T, conn io.Writer, b []byte) {
	t.Helper()
	for len(b) > 0 {
		n := min(len(b), ptywire.MaxData)
		if err := ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPData, Data: b[:n]}); err != nil {
			t.Fatal(err)
		}
		b = b[n:]
	}
}

func endTCP(t *testing.T, conn io.Writer) {
	t.Helper()
	if err := ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPEnd}); err != nil {
		t.Fatal(err)
	}
}

// waitClosed waits, bounded, for the guest to close the tunnel.
func waitClosed(t *testing.T, conn io.ReadCloser) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := ptywire.Read(conn); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("after both ends: %v, want EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the guest kept the tunnel open after both ends")
	}
}

// The client ends first; the port still answers, here with the hash of what
// it got. Several MiB, so that the frames and the buffers wrap many times.
func TestTCPClientEndsFirst(t *testing.T) {
	_, base := tunnelServer(t)
	port := listen(t, func(c *net.TCPConn) {
		h := sha256.New()
		if _, err := io.Copy(h, c); err != nil {
			return
		}
		io.WriteString(c, hex.EncodeToString(h.Sum(nil)))
	})
	conn := dialTCP(t, base, strconv.Itoa(port))
	data := make([]byte, 5<<20+123)
	rand.Read(data)
	sum := sha256.Sum256(data)
	go func() {
		sendTCP(t, conn, data)
		endTCP(t, conn)
	}()
	if got := string(readTCP(t, conn)); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("the port got %s, want %x", got, sum)
	}
	waitClosed(t, conn)
}

// The port ends first; the client may still send, and the port gets it all.
func TestTCPPortEndsFirst(t *testing.T) {
	_, base := tunnelServer(t)
	got := make(chan []byte, 1)
	port := listen(t, func(c *net.TCPConn) {
		io.WriteString(c, "hello")
		c.CloseWrite()
		b, _ := io.ReadAll(c)
		got <- b
	})
	conn := dialTCP(t, base, strconv.Itoa(port))
	if b := readTCP(t, conn); string(b) != "hello" {
		t.Fatalf("got %q", b)
	}
	data := bytes.Repeat([]byte("after the port's end "), 50000)
	sendTCP(t, conn, data)
	endTCP(t, conn)
	select {
	case b := <-got:
		if !bytes.Equal(b, data) {
			t.Fatalf("the port got %d bytes, want %d", len(b), len(data))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the port never got the client's end")
	}
	waitClosed(t, conn)
}

// A client that leaves without an end closes the port's connection, and the
// tunnel counts as a request in flight for as long as it is open.
func TestTCPClientLeaves(t *testing.T) {
	s, base := tunnelServer(t)
	closed := make(chan struct{})
	port := listen(t, func(c *net.TCPConn) {
		io.Copy(io.Discard, c)
		close(closed)
	})
	conn := dialTCP(t, base, strconv.Itoa(port))
	sendTCP(t, conn, []byte("x"))
	if n := s.Status().InFlight; n != 1 {
		t.Fatalf("in flight with a tunnel open: %d", n)
	}
	conn.Close()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the port's connection stayed open")
	}
	for i := 0; s.Status().InFlight != 0; i++ {
		if i == 100 {
			t.Fatalf("in flight after the tunnel: %d", s.Status().InFlight)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTCPRefusals(t *testing.T) {
	_, base := tunnelServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()

	answer := func(port string) (int, string) {
		t.Helper()
		_, err := ptywire.Dial(t.Context(), &http.Transport{}, base+"/v1/tcp/"+port, nil, ptywire.TCPProtocol)
		var se *ptywire.StatusError
		if !errors.As(err, &se) {
			t.Fatalf("port %s: %v", port, err)
		}
		defer se.Response.Body.Close()
		var e proto.Error
		json.NewDecoder(se.Response.Body).Decode(&e)
		return se.Response.StatusCode, e.Error
	}
	if code, msg := answer(closedPort); code != http.StatusBadGateway || !strings.Contains(msg, "nothing is listening on port "+closedPort) {
		t.Errorf("a closed port: %d %q", code, msg)
	}
	for _, p := range []string{"0", "65536", "abc", "022", "-1"} {
		if code, _ := answer(p); code != http.StatusBadRequest {
			t.Errorf("port %q: %d", p, code)
		}
	}
	resp, err := http.Post(base+"/v1/tcp/"+closedPort, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("without an upgrade: %d", resp.StatusCode)
	}
	// Data after the client's end. The port keeps its side open: the only
	// thing that may end the tunnel is the guest refusing the frame.
	port := listen(t, func(c *net.TCPConn) {
		io.Copy(io.Discard, c)
		<-t.Context().Done()
	})
	conn := dialTCP(t, base, strconv.Itoa(port))
	endTCP(t, conn)
	sendTCP(t, conn, []byte("late"))
	if f, err := ptywire.Read(conn); err == nil {
		t.Errorf("data after the end: got a frame %#x", f.Type)
	}
}

// A client that stops answering the guest's pings, as one whose connection
// died without a word (a fork on gVisor does that to the original's), loses
// the tunnel: else it would count as in flight for ever and the sandbox would
// never pause.
func TestTCPDeadClientIsDropped(t *testing.T) {
	s, base := tunnelServer(t)
	s.tcpPing = 30 * time.Millisecond
	closed := make(chan struct{})
	port := listen(t, func(c *net.TCPConn) {
		io.Copy(io.Discard, c)
		close(closed)
	})
	conn := dialTCP(t, base, strconv.Itoa(port))
	sendTCP(t, conn, []byte("x"))
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the guest kept the tunnel of a client that doesn't answer")
	}
	for i := 0; s.Status().InFlight != 0; i++ {
		if i == 100 {
			t.Fatalf("in flight: %d", s.Status().InFlight)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// One that answers keeps it, idle, for longer than it takes to drop one that
// doesn't. The pings are far enough apart for a busy machine: a client held up
// for tcpPingMiss of them is dropped, as it should be.
func TestTCPLiveClientIsKept(t *testing.T) {
	s, base := tunnelServer(t)
	s.tcpPing = 300 * time.Millisecond
	port := listen(t, func(c *net.TCPConn) { io.Copy(c, c) })
	conn := dialTCP(t, base, strconv.Itoa(port))
	pings, got := 0, ""
	sendTCP(t, conn, []byte("first"))
	deadline := time.Now().Add((tcpPingMiss + 2) * s.tcpPing)
	for time.Now().Before(deadline) || pings < tcpPingMiss+2 {
		f, err := ptywire.Read(conn)
		if err != nil {
			t.Fatalf("after %d pings: %v", pings, err)
		}
		switch f.Type {
		case ptywire.TCPPing:
			pings++
			if err := ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPPong}); err != nil {
				t.Fatal(err)
			}
		case ptywire.TCPData:
			got += string(f.Data)
		}
	}
	sendTCP(t, conn, []byte("-second"))
	for got != "first-second" {
		f, err := ptywire.Read(conn)
		if err != nil {
			t.Fatal(err)
		}
		if f.Type == ptywire.TCPData {
			got += string(f.Data)
		}
	}
}

// The same while the port keeps sending: the client's connection died without
// a word, so nobody reads it, its buffers fill and the write blocks. That must
// not hold up the deadline of the pings.
func TestTCPDeadClientIsDroppedWhileSending(t *testing.T) {
	s, base := tunnelServer(t)
	s.tcpPing = 50 * time.Millisecond
	closed := make(chan struct{})
	port := listen(t, func(c *net.TCPConn) {
		defer close(closed)
		b := make([]byte, 64<<10)
		for {
			if _, err := c.Write(b); err != nil {
				return
			}
		}
	})
	dialTCP(t, base, strconv.Itoa(port)) // never read
	if n := s.Status().InFlight; n != 1 {
		t.Fatalf("in flight with a tunnel open: %d", n)
	}
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the guest kept the tunnel of a client that reads nothing")
	}
	for i := 0; s.Status().InFlight != 0; i++ {
		if i == 100 {
			t.Fatalf("in flight: %d", s.Status().InFlight)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A port that takes its time to read says nothing about the client, whose pongs
// wait behind the data.
func TestTCPSlowPortKeepsItsClient(t *testing.T) {
	s, base := tunnelServer(t)
	s.tcpPing = 30 * time.Millisecond
	read := make(chan struct{})
	port := listen(t, func(c *net.TCPConn) {
		<-read
		n, _ := io.Copy(io.Discard, c)
		io.WriteString(c, strconv.FormatInt(n, 10))
	})
	conn := dialTCP(t, base, strconv.Itoa(port))
	const size = 32 << 20 // more than the sockets on the way hold
	sent := make(chan error, 1)
	stop := make(chan struct{})
	var mu sync.Mutex // whole frames
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				mu.Lock()
				ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPPong})
				mu.Unlock()
			}
		}
	}()
	defer close(stop)
	go func() {
		data := make([]byte, ptywire.MaxData)
		var err error
		for n := 0; n < size && err == nil; n += len(data) {
			mu.Lock()
			err = ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPData, Data: data})
			mu.Unlock()
		}
		if err == nil {
			mu.Lock()
			err = ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPEnd})
			mu.Unlock()
		}
		sent <- err
	}()
	time.Sleep((tcpPingMiss + 5) * s.tcpPing)
	close(read)
	got := ""
	for {
		f, err := ptywire.Read(conn)
		if err != nil {
			t.Fatalf("after %q: %v", got, err)
		}
		if f.Type == ptywire.TCPData {
			got += string(f.Data)
		}
		if f.Type == ptywire.TCPEnd {
			break
		}
	}
	if err := <-sent; err != nil || got != strconv.Itoa(size) {
		t.Errorf("the port got %s bytes, %v", got, err)
	}
}

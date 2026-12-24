//go:build linux

package transport

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// oneConnListener hands out a single connection, then blocks until Close.
type oneConnListener struct {
	c    chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *oneConnListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *oneConnListener) Addr() net.Addr { return vsockAddr{} }

// The http.Server interrupts its background read between two requests with a
// deadline and only recognizes a net.Error there. With any other error it
// cancels the connection's context, and every later request on that
// keep-alive connection starts already canceled.
func TestVsockConnKeepAliveRequestsAreNotCanceled(t *testing.T) {
	// A socketpair has the same non-blocking *os.File behaviour as AF_VSOCK
	// and needs no vsock transport in the kernel.
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	server := &vsockConn{f: os.NewFile(uintptr(fds[0]), "server")}
	client := &vsockConn{f: os.NewFile(uintptr(fds[1]), "client")}
	defer client.Close()
	ln := &oneConnListener{c: make(chan net.Conn, 1), done: make(chan struct{})}
	ln.c <- server
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond) // let the background read start
		if err := r.Context().Err(); err != nil {
			io.WriteString(w, err.Error())
			return
		}
		io.WriteString(w, "ok")
	})}
	go srv.Serve(ln)
	defer srv.Close()

	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(client)
	for i := range 3 {
		req, _ := http.NewRequest("POST", "http://guest/", strings.NewReader("{}"))
		if err := req.Write(client); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		if string(b) != "ok" {
			t.Fatalf("request %d: handler context: %s", i+1, b)
		}
	}
}

func TestVsockConnErrorsAreNetErrors(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := &vsockConn{f: os.NewFile(uintptr(fds[0]), "a")}
	b := &vsockConn{f: os.NewFile(uintptr(fds[1]), "b")}
	buf := make([]byte, 1)
	_ = a.SetReadDeadline(time.Now().Add(-time.Second))
	_, err = a.Read(buf)
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expired deadline: %T %v, want a net.Error timeout", err, err)
	}
	_ = a.SetReadDeadline(time.Time{})
	b.Close()
	if _, err := a.Read(buf); err != io.EOF {
		t.Fatalf("peer closed: %v, want io.EOF", err)
	}
	a.Close()
	if _, err := a.Read(buf); !strings.Contains(err.Error(), net.ErrClosed.Error()) {
		t.Fatalf("closed conn: %v, want net.ErrClosed", err)
	}
}

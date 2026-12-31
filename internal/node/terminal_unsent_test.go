//go:build linux || darwin

package node

import (
	"bufio"
	"net"
	"net/http"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/transport"
)

// Under a terminal, the connection to the gateway holds little that the gateway
// has no room for, also when it is one of the tunnel's.
func TestTerminalLimitsItsTunnel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	gw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan int, 1)
	go serveConn(&readConn{Conn: c, r: bufio.NewReader(c)}, &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h, _, err := http.NewResponseController(transport.Unsent(w)).Hijack()
		if err != nil {
			t.Error(err)
			got <- 0
			return
		}
		defer h.Close()
		n := 0
		rc, _ := c.(*net.TCPConn).SyscallConn()
		_ = rc.Control(func(fd uintptr) { n, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT) })
		if err != nil {
			t.Error(err)
		}
		got <- n
	})})
	if _, err := gw.Write([]byte("GET / HTTP/1.1\r\nHost: node\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if n := <-got; n != 64<<10 {
		t.Errorf("the connection takes %d unsent bytes", n)
	}
}

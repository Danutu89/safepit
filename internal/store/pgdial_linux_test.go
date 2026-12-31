package store

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// When the machine of the database left the network, a query under way failed
// after 21 s. Without these options it still waited 14 minutes later, with the
// database long back.
func TestPostgresConnectionsGiveUpOnSilence(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := dialPostgres(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	raw, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	raw.Control(func(fd uintptr) {
		for opt, want := range map[int]int{unix.TCP_USER_TIMEOUT: 20000, unix.TCP_KEEPIDLE: 10, unix.TCP_KEEPCNT: 4} {
			if got, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, opt); err != nil || got != want {
				t.Errorf("option %d = %d %v, want %d", opt, got, err, want)
			}
		}
	})
}

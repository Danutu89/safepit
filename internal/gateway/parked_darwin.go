package gateway

import (
	"net"

	"golang.org/x/sys/unix"
)

// tcpsEstablished is TCPS_ESTABLISHED of <netinet/tcp_fsm.h>.
const tcpsEstablished = 4

// tcpEnded is as on Linux.
func tcpEnded(c *net.TCPConn) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return true
	}
	ended := false
	err = raw.Control(func(fd uintptr) {
		info, err := unix.GetsockoptTCPConnectionInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_CONNECTION_INFO)
		ended = err == nil && info.State != tcpsEstablished
	})
	return ended || err != nil
}

package tcpalive

import (
	"net"

	"golang.org/x/sys/unix"
)

const canTell = true

// unanswered is how many keepalive probes were sent since the last answer.
func unanswered(c *net.TCPConn) int {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0
	}
	n := 0
	raw.Control(func(fd uintptr) {
		if info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
			n = int(info.Probes)
		}
	})
	return n
}

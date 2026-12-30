package gateway

import (
	"net"

	"golang.org/x/sys/unix"
)

// tcpEnded reports whether the other end of c closed it, or the kernel gave it
// up. Under TLS that can't be told from what there is to read.
func tcpEnded(c *net.TCPConn) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return true // closed here
	}
	ended := false
	err = raw.Control(func(fd uintptr) {
		info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		ended = err == nil && info.State != unix.BPF_TCP_ESTABLISHED
	})
	return ended || err != nil
}

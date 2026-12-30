//go:build linux || darwin

package transport

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func setMaxUnsent(rc syscall.RawConn) {
	_ = rc.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, maxUnsent)
	})
}

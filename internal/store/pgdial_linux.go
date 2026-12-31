package store

import "golang.org/x/sys/unix"

// giveUpAfterSilence bounds how long what was sent may wait to be confirmed:
// meanwhile there are no keepalives. Without it the connection still works.
func giveUpAfterSilence(fd uintptr) {
	unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(pgSilence.Milliseconds()))
}

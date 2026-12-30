package transport

import (
	"bufio"
	"net"
	"net/http"
)

// maxUnsent is what a connection of Unsent takes before the other side has room
// for it.
const maxUnsent = 64 << 10

// Unsent is w for a proxied terminal. Once it is taken over, its connection
// holds little output of its own: the kernel would let that grow to 4 MiB while
// the other side doesn't read, and all of it is shown before what comes after a
// Ctrl-C. What is on its way is not limited, so neither is the speed.
func Unsent(w http.ResponseWriter) http.ResponseWriter { return unsentWriter{w} }

type unsentWriter struct{ http.ResponseWriter }

func (w unsentWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w unsentWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		limitUnsent(c)
	}
	return c, rw, err
}

// limitUnsent looks for the socket below c. Without one nothing changes.
func limitUnsent(c net.Conn) {
	for {
		switch s := c.(type) {
		case *net.TCPConn:
			if rc, err := s.SyscallConn(); err == nil {
				setMaxUnsent(rc)
			}
			return
		case *net.UnixConn:
			_ = s.SetWriteBuffer(maxUnsent)
			return
		case interface{ NetConn() net.Conn }: // *tls.Conn and our own
			c = s.NetConn()
		default:
			return
		}
	}
}

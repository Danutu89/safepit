// Package tcpalive tells early that the other end of a waiting connection
// stopped answering, without giving the connection up any sooner. An address
// that changed and an outage of some seconds look the same at first: after the
// one the connection is dead, after the other it goes on, with what was sent
// into it meanwhile.
package tcpalive

import (
	"net"
	"time"
)

// keepAlive asks after 4 s without a word and then every 2 s. The connection
// ends after 154 s without an answer, about what it takes with Go's defaults.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 4 * time.Second, Interval: 2 * time.Second, Count: 75}

// silentProbes is how many questions in a row have no answer on a connection
// that is Silent: the last of them may still be on its way.
const silentProbes = 2

// Watch makes the kernel ask the other end of c often enough for Silent. It
// reports false, and changes nothing, where Silent can't tell: on a connection
// that is not TCP underneath, and on systems other than Linux.
func Watch(c net.Conn) bool {
	tc := tcpConn(c)
	return tc != nil && canTell && tc.SetKeepAliveConfig(keepAlive) == nil
}

// Silent reports whether the other end of c, which Watch has seen, left the
// last questions unanswered. It may answer again.
func Silent(c net.Conn) bool {
	tc := tcpConn(c)
	return tc != nil && unanswered(tc) >= silentProbes
}

// tcpConn returns the TCP connection under c (TLS, a buffer), or nil.
func tcpConn(c net.Conn) *net.TCPConn {
	for {
		switch v := c.(type) {
		case *net.TCPConn:
			return v
		case interface{ NetConn() net.Conn }:
			c = v.NetConn()
		default:
			return nil
		}
	}
}

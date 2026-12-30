//go:build !linux && !darwin

package gateway

import "net"

// tcpEnded can't tell here: a request finds out.
func tcpEnded(*net.TCPConn) bool { return false }

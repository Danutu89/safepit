//go:build !linux

package tcpalive

import "net"

const canTell = false

func unanswered(*net.TCPConn) int { return 0 }

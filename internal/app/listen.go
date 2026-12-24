package app

import "net"

// listenTCP listens on addr; with reusePort it sets SO_REUSEPORT so several
// gateway processes can bind the same port (linux and darwin only).
func listenTCP(addr string, reusePort bool) (net.Listener, error) {
	if reusePort {
		return listenReusePort(addr)
	}
	return net.Listen("tcp", addr)
}

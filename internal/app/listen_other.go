//go:build !linux && !darwin

package app

import (
	"errors"
	"net"
)

func listenReusePort(string) (net.Listener, error) {
	return nil, errors.New("--reuse-port is only supported on linux and darwin")
}

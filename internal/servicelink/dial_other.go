//go:build !linux

package servicelink

import (
	"context"
	"net"
)

// DialHost connects to a socket of the host.
func DialHost(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

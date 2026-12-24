//go:build !linux

package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
)

// gVisor runs only on Linux; here these serve the tests with a fake runsc.

func mountSockDir(string) error   { return nil }
func unmountSockDir(string) error { return nil }

func dialGuestSocket(ctx context.Context, path string) (net.Conn, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("runtime: guest socket: %w", err)
	}
	if st.Mode().Type() != os.ModeSocket {
		return nil, fmt.Errorf("runtime: %s is not a socket", path)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

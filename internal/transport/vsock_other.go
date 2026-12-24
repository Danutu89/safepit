//go:build !linux

package transport

import (
	"context"
	"net"
)

// listenVsock is the guest-side AF_VSOCK listener. AF_VSOCK only exists on
// Linux; every other platform gets ErrVsockUnsupported.
func listenVsock(port uint32) (net.Listener, error) {
	_ = port
	return nil, ErrVsockUnsupported
}

// DialVsock connects from the guest to a vsock port on another CID. AF_VSOCK
// only exists on Linux.
func DialVsock(ctx context.Context, cid, port uint32) (net.Conn, error) {
	_, _, _ = ctx, cid, port
	return nil, ErrVsockUnsupported
}

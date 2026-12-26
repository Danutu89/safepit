//go:build !linux

package guest

import (
	"context"
	"errors"
	"net"
)

// TransparentEgress is only for the Linux of a VM.
type TransparentEgress struct{}

// StartTransparentEgress fails outside Linux.
func StartTransparentEgress(func(context.Context) (net.Conn, error)) (*TransparentEgress, error) {
	return nil, errors.New("guest: transparent egress is only supported on linux")
}

// Close does nothing.
func (*TransparentEgress) Close() error { return nil }

// UseTransparentDNS fails outside Linux.
func UseTransparentDNS(string) error {
	return errors.New("guest: transparent egress is only supported on linux")
}

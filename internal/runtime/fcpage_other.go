//go:build !linux

package runtime

import (
	"context"
	"errors"
	"net"
)

func canPageMemory() bool { return false }

func startPager(context.Context, *net.UnixListener, pagedMemory, int) (guestPager, error) {
	return nil, errors.ErrUnsupported
}

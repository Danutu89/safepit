//go:build !linux

package runtime

import (
	"context"
	"errors"
	"net"
	"os"
)

func canLoadMemory() bool { return false }

func eagerMemory(*os.File) bool { return false }

func loadMemory(context.Context, *net.UnixListener, *os.File, int) error {
	return errors.ErrUnsupported
}

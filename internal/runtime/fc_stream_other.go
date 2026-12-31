//go:build !linux

package runtime

import (
	"context"
	"errors"
	"os"
)

const canCaptureMemory = false

func captureMemory(context.Context, int, []uffdRegion, int64, func(int64) error) (*os.File, error) {
	return nil, errors.ErrUnsupported
}

func ownMemoryLeft() int64 { return -1 }

//go:build !linux

package runtime

import "errors"

// Only Linux runs Firecracker.
func pinProcess(int, func() uint32) error { return errors.ErrUnsupported }

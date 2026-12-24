//go:build !linux

package guest

import "errors"

// ErrInitUnsupported is returned by RunInit outside Linux.
var ErrInitUnsupported = errors.New("guest: init mode is only supported on linux")

// RunInit is a stub outside Linux: PID 1 init mode is Linux-only.
func RunInit(cfg InitConfig) error {
	_ = cfg
	return ErrInitUnsupported
}

// RunContainerInit is a stub outside Linux.
func RunContainerInit(cfg InitConfig) (int, error) {
	_ = cfg
	return 1, ErrInitUnsupported
}

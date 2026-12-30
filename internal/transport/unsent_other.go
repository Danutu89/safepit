//go:build !linux && !darwin

package transport

import "syscall"

func setMaxUnsent(syscall.RawConn) {}

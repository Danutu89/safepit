//go:build darwin

package main

import "golang.org/x/sys/unix"

const (
	cliTermiosGet = unix.TIOCGETA
	cliTermiosSet = unix.TIOCSETA
)

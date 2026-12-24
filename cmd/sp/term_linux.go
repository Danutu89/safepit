//go:build linux

package main

import "golang.org/x/sys/unix"

const (
	cliTermiosGet = unix.TCGETS
	cliTermiosSet = unix.TCSETS
)

//go:build !linux && !darwin

package main

import (
	"errors"
	"io"
	"os"
)

func isTerminal(fd uintptr) bool { return false }

func readPasswordNoEcho(f *os.File, out io.Writer, prompt string) (string, error) {
	return "", errors.New("no-echo prompt is not supported on this platform")
}

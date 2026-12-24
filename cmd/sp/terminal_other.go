//go:build !linux && !darwin

package main

import (
	"errors"
	"os"
)

func terminalSize(*os.File) (rows, cols uint16) { return 0, 0 }

func makeRaw(*os.File) (restore func(), err error) {
	return nil, errors.New("terminals are not supported on this platform")
}

func notifyResize(chan<- os.Signal) {}

func notifyEnd(chan<- os.Signal) {}

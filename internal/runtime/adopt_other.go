//go:build !linux

package runtime

import (
	"errors"
	"os"
)

// realProcs: only Linux runs Firecracker, and only there can a VMM be adopted.
type realProcs struct{}

var errNoProc = errors.New("runtime: processes can only be adopted on Linux")

func (realProcs) bootID() (string, error)                   { return "", errNoProc }
func (realProcs) inspect(int) (procInfo, error)             { return procInfo{}, errNoProc }
func (realProcs) attach(int) (Process, error)               { return nil, errNoProc }
func (realProcs) openConsole(int, uint64) (*os.File, error) { return nil, errNoProc }
func (realProcs) peer(string) (int, error)                  { return 0, errNoProc }
func (realProcs) inCgroup(string) []int                     { return nil }

//go:build !linux

package handover

import (
	"errors"
	"net"
	"syscall"
	"time"
)

// PeerPID is not known here. The mode of the socket keeps other users away.
func PeerPID(*net.UnixConn) (int, error) { return 0, nil }

// Process is another process, by its number: these systems only serve
// development.
type Process struct{ pid int }

// OpenProcess returns a handle on the process pid.
func OpenProcess(pid int) (*Process, error) { return &Process{pid}, nil }

// Close gives the handle up.
func (p *Process) Close() error { return nil }

// Kill ends the process and waits until it is gone.
func (p *Process) Kill(limit time.Duration) error {
	if p.pid <= 1 {
		return errors.New("handover: nobody knows which process to kill")
	}
	if err := syscall.Kill(p.pid, syscall.SIGKILL); err != nil {
		return nil // gone
	}
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if syscall.Kill(p.pid, 0) != nil {
			return nil
		}
	}
	return errors.New("handover: the process that was killed is still there")
}

// SameCgroup is always so where there are none.
func SameCgroup(int) bool { return true }

//go:build linux

package handover

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// PeerPID is the process on the other end of c. It must run as root or as the
// user of this one.
func PeerPID(c *net.UnixConn) (int, error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := rc.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, fmt.Errorf("handover: who is on the other end: %w", credErr)
	}
	if err := allowed(int(cred.Uid)); err != nil {
		return 0, err
	}
	return int(cred.Pid), nil
}

// Process is a handle on another process, which stays that of this one also
// when its number goes to another.
type Process struct{ fd int }

// OpenProcess returns a handle on the process pid.
func OpenProcess(pid int) (*Process, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("handover: process %d: %w", pid, err)
	}
	return &Process{fd: fd}, nil
}

// Close gives the handle up.
func (p *Process) Close() error { return unix.Close(p.fd) }

// Kill ends the process and waits until it is gone.
func (p *Process) Kill(limit time.Duration) error {
	if err := unix.PidfdSendSignal(p.fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("handover: kill: %w", err)
	}
	for deadline := time.Now().Add(limit); ; {
		left := time.Until(deadline)
		if left <= 0 {
			return errors.New("handover: the process that was killed is still there")
		}
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}, int(left.Milliseconds())+1)
		if n > 0 {
			return nil
		}
		if err != nil && !errors.Is(err, unix.EINTR) {
			return os.NewSyscallError("poll", err)
		}
	}
}

// SameCgroup reports whether the process pid is in the cgroup of this one, and
// so in its systemd unit.
func SameCgroup(pid int) bool {
	mine, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return true
	}
	its, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	return err != nil || bytes.Equal(mine, its)
}

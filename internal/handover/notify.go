package handover

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

// Notify tells systemd something about the service (sd_notify). It does nothing
// when the process isn't one of Type=notify.
func Notify(lines ...string) error {
	c, err := notifySocket()
	if c == nil || err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte(strings.Join(lines, "\n")))
	return err
}

func notifySocket() (*net.UnixConn, error) {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil, nil
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return nil, fmt.Errorf("systemd: %w", err)
	}
	return c, nil
}

// NotifyBarrier waits until systemd has read all that this process told it
// before: it closes a pipe that comes with the message. A process may not end
// earlier, or what it said counts for nothing.
func NotifyBarrier(limit time.Duration) error {
	c, err := notifySocket()
	if c == nil || err != nil {
		return err
	}
	defer c.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	rc, err := w.SyscallConn()
	if err != nil {
		w.Close()
		return err
	}
	// Go's WriteMsgUnix is not for a datagram socket that is connected.
	sc, err := c.SyscallConn()
	if err != nil {
		w.Close()
		return err
	}
	var sent error
	err = rc.Control(func(fd uintptr) {
		err := sc.Write(func(sock uintptr) bool {
			sent = syscall.Sendmsg(int(sock), []byte("BARRIER=1"), syscall.UnixRights(int(fd)), nil, 0)
			return sent != syscall.EAGAIN
		})
		sent = errors.Join(sent, err)
	})
	w.Close()
	if err := errors.Join(err, sent); err != nil {
		return fmt.Errorf("systemd: %w", err)
	}
	if err := r.SetReadDeadline(time.Now().Add(limit)); err != nil {
		return err
	}
	if _, err := r.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
		return errors.New("systemd: it does not answer")
	}
	return nil
}

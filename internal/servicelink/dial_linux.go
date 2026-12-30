//go:build linux

package servicelink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// nobody is who the node is for a service.
const nobody = 65534

// DialHost connects to a socket of the host. A node that runs as root does it as
// the user nobody. MariaDB, MySQL and Postgres can let a local user in by the ID
// that the kernel tells them, without a password: every sandbox would be root
// there. It also keeps a service from being a socket that only root may use,
// such as Docker's or one of the node's own.
func DialHost(ctx context.Context, path string) (net.Conn, error) {
	if os.Geteuid() != 0 {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}
	for {
		c, err := dialAsNobody(path)
		// Its queue of new connections is full: a non-blocking connect to a Unix
		// socket doesn't wait for a place.
		if !errors.Is(err, unix.EAGAIN) {
			return c, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func dialAsNobody(path string) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close() // FileConn has its own
	done := make(chan error, 1)
	go func() { done <- asNobody(func() error { return unix.Connect(fd, &unix.SockaddrUnix{Name: path}) }) }()
	if err := <-done; err != nil {
		return nil, fmt.Errorf("connect to %s: %w", path, err)
	}
	return net.FileConn(f)
}

// asNobody runs do in a thread that is the user nobody, without groups. The
// effective IDs are those of the thread alone, so nothing else in the process
// changes. It must be the only thing its goroutine does: when the thread can't be
// root again, it ends with the goroutine.
func asNobody(do func() error) error {
	runtime.LockOSThread()
	groups, err := syscall.Getgroups()
	if err != nil {
		runtime.UnlockOSThread()
		return err
	}
	set := func(uid, gid uintptr, groups []uint32) error {
		const keep = ^uintptr(0)
		ids := func() error {
			if _, _, e := unix.RawSyscall(unix.SYS_SETRESGID, keep, gid, keep); e != 0 {
				return e
			}
			return setGroups(groups)
		}
		user := func() error {
			if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, keep, uid, keep); e != 0 {
				return e
			}
			return nil
		}
		// Only root may change its groups.
		if uid == 0 {
			return errors.Join(user(), ids())
		}
		if err := ids(); err != nil {
			return err
		}
		return user()
	}
	own := make([]uint32, len(groups))
	for i, g := range groups {
		own[i] = uint32(g)
	}
	gid := uintptr(os.Getegid())
	err = set(nobody, nobody, nil)
	if err == nil {
		err = do()
	} else {
		err = fmt.Errorf("become the user nobody: %w", err)
	}
	if set(0, gid, own) == nil {
		runtime.UnlockOSThread()
	}
	return err
}

func setGroups(groups []uint32) error {
	var p unsafe.Pointer
	if len(groups) > 0 {
		p = unsafe.Pointer(&groups[0])
	}
	if _, _, e := unix.RawSyscall(unix.SYS_SETGROUPS, uintptr(len(groups)), uintptr(p), 0); e != 0 {
		return e
	}
	return nil
}

//go:build linux

package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// vsockAddr is a net.Addr for AF_VSOCK.
type vsockAddr struct {
	cid  uint32
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return fmt.Sprintf("%d:%d", a.cid, a.port) }

func sockaddrVM(sa unix.Sockaddr) vsockAddr {
	if vm, ok := sa.(*unix.SockaddrVM); ok {
		return vsockAddr{cid: vm.CID, port: vm.Port}
	}
	return vsockAddr{}
}

// vsockConn adapts a non-blocking AF_VSOCK socket to net.Conn. Go's
// net.FileConn does not recognize AF_VSOCK socket addresses, so the fd is
// wrapped in os.File (non-blocking descriptors go to the runtime poller,
// which supports deadlines and wakes blocked I/O on Close).
type vsockConn struct {
	f      *os.File
	local  vsockAddr
	remote vsockAddr
}

func (c *vsockConn) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	return n, c.netErr("read", err)
}

func (c *vsockConn) Write(p []byte) (int, error) {
	n, err := c.f.Write(p)
	return n, c.netErr("write", err)
}

func (c *vsockConn) Close() error         { return c.netErr("close", c.f.Close()) }
func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return c.remote }

// netErr turns the *fs.PathError of os.File into the *net.OpError that users
// of a net.Conn expect. It is not cosmetic: http.Server interrupts its
// background read with a deadline and ignores the result only if it is a
// net.Error; anything else cancels the context of every later request on the
// same connection.
func (c *vsockConn) netErr(op string, err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	if errors.Is(err, os.ErrClosed) {
		err = net.ErrClosed
	}
	return &net.OpError{Op: op, Net: "vsock", Source: c.local, Addr: c.remote, Err: err}
}

func (c *vsockConn) SetDeadline(t time.Time) error      { return c.f.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.f.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.f.SetWriteDeadline(t) }

// CloseWrite half-closes the connection (sends FIN), so a forwarder can
// propagate EOF without tearing down the reverse direction. It goes through
// SyscallConn so Close cannot race with shutdown on a reused fd.
func (c *vsockConn) CloseWrite() error {
	rc, err := c.f.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = unix.Shutdown(int(fd), unix.SHUT_WR)
	}); err != nil {
		return err
	}
	return serr
}

// vsockListener is the guest-side AF_VSOCK listener. The non-blocking fd
// lives in an os.File, so Accept waits in the runtime poller instead of
// polling by hand, and Close wakes it.
type vsockListener struct {
	f      *os.File
	addr   vsockAddr
	closed atomic.Bool
}

// vsockBuffer is how much the host may send before the guest has read it. The
// kernel's 256 KiB makes it wait, and wakes the guest, every 192 KiB.
const vsockBuffer = 1 << 20

func listenVsock(port uint32) (net.Listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("transport: vsock socket: %w", err)
	}
	// The connections it accepts have the same buffer. Best effort: with the
	// kernel's own they work the same, slower.
	for _, opt := range []int{unix.SO_VM_SOCKETS_BUFFER_MAX_SIZE, unix.SO_VM_SOCKETS_BUFFER_SIZE} {
		_ = unix.SetsockoptUint64(fd, unix.AF_VSOCK, opt, vsockBuffer)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("transport: vsock bind :%d: %w", port, err)
	}
	if err := unix.Listen(fd, unix.SOMAXCONN); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("transport: vsock listen :%d: %w", port, err)
	}
	local := vsockAddr{cid: unix.VMADDR_CID_ANY, port: port}
	if sa, err := unix.Getsockname(fd); err == nil {
		local = sockaddrVM(sa)
	}
	f := os.NewFile(uintptr(fd), fmt.Sprintf("vsock:%d", port))
	if f == nil {
		unix.Close(fd)
		return nil, errors.New("transport: vsock: cannot wrap listener fd")
	}
	return &vsockListener{f: f, addr: local}, nil
}

func (l *vsockListener) Accept() (net.Conn, error) {
	if l.closed.Load() {
		return nil, net.ErrClosed
	}
	rc, err := l.f.SyscallConn()
	if err != nil {
		return nil, l.acceptErr(err)
	}
	var (
		nfd  int
		sa   unix.Sockaddr
		aerr error
	)
	err = rc.Read(func(fd uintptr) bool {
		nfd, sa, aerr = unix.Accept4(int(fd), unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		if errors.Is(aerr, unix.EINTR) {
			return false
		}
		return !errors.Is(aerr, unix.EAGAIN)
	})
	if err != nil {
		return nil, l.acceptErr(err)
	}
	if aerr != nil {
		return nil, l.acceptErr(aerr)
	}
	f := os.NewFile(uintptr(nfd), "vsock")
	if f == nil {
		unix.Close(nfd)
		return nil, errors.New("transport: vsock: cannot wrap accepted fd")
	}
	return &vsockConn{f: f, local: l.addr, remote: sockaddrVM(sa)}, nil
}

func (l *vsockListener) acceptErr(err error) error {
	if l.closed.Load() || errors.Is(err, os.ErrClosed) || errors.Is(err, unix.EBADF) || errors.Is(err, unix.EINVAL) {
		return net.ErrClosed
	}
	return os.NewSyscallError("accept", err)
}

func (l *vsockListener) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	return l.f.Close()
}

func (l *vsockListener) Addr() net.Addr { return l.addr }

// DialVsock connects from the guest to a vsock port on another CID (for the
// host, use VMADDRCIDHost). The connection attempt respects ctx's deadline
// and cancellation.
func DialVsock(ctx context.Context, cid, port uint32) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("transport: vsock socket: %w", err)
	}
	err = unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port})
	pending := errors.Is(err, unix.EINPROGRESS) || errors.Is(err, unix.EAGAIN)
	if err != nil && !pending {
		unix.Close(fd)
		return nil, fmt.Errorf("transport: vsock connect %d:%d: %w", cid, port, err)
	}
	f := os.NewFile(uintptr(fd), fmt.Sprintf("vsock:%d:%d", cid, port))
	if f == nil {
		unix.Close(fd)
		return nil, errors.New("transport: vsock: cannot wrap connected fd")
	}
	if pending {
		if err := waitVsockConnect(ctx, f); err != nil {
			f.Close()
			return nil, err
		}
	}
	local := vsockAddr{}
	if rc, err := f.SyscallConn(); err == nil {
		_ = rc.Control(func(fd uintptr) {
			if sa, err := unix.Getsockname(int(fd)); err == nil {
				local = sockaddrVM(sa)
			}
		})
	}
	return &vsockConn{f: f, local: local, remote: vsockAddr{cid: cid, port: port}}, nil
}

// waitVsockConnect waits in the runtime poller for a non-blocking connect to
// finish and reports the socket's pending error. The end of ctx interrupts it.
func waitVsockConnect(ctx context.Context, f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("transport: vsock connect: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = f.SetWriteDeadline(time.Unix(1, 0)) })
	var serr error
	err = rc.Write(func(fd uintptr) bool {
		n, perr := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}, 0)
		for errors.Is(perr, unix.EINTR) {
			n, perr = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}, 0)
		}
		if n == 0 && perr == nil {
			return false // still connecting
		}
		if serr = perr; serr != nil {
			return true
		}
		var soerr int
		if soerr, serr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ERROR); serr == nil && soerr != 0 {
			serr = unix.Errno(soerr)
		}
		return true
	})
	if !stop() {
		// The deadline is or will be in the past: the connection is of no use.
		return ctx.Err()
	}
	if err == nil {
		err = serr
	}
	if err != nil {
		return fmt.Errorf("transport: vsock connect: %w", err)
	}
	return nil
}

package app

import (
	"context"
	"net"
	"os"
	"sync"
	"syscall"
)

// localListener carries the connections of the in-process node to the gateway
// (role all) over socket pairs. Nothing outside this process can dial it, so
// it needs no TLS, whatever certificate the public listener has (or does not
// have yet), and with --reuse-port it never reaches another replica.
type localListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newLocalListener() *localListener {
	return &localListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Dial returns the node's end of a new connection once the server accepted
// the other one.
func (l *localListener) Dial(ctx context.Context) (net.Conn, error) {
	client, server, err := socketPair()
	if err != nil {
		return nil, err
	}
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		err = net.ErrClosed
	case <-ctx.Done():
		err = ctx.Err()
	}
	client.Close()
	server.Close()
	return nil, err
}

func (l *localListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *localListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *localListener) Addr() net.Addr { return &net.UnixAddr{Net: "unix", Name: "in-process"} }

// socketPair returns two connected stream sockets that no child inherits.
func socketPair() (net.Conn, net.Conn, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, os.NewSyscallError("socketpair", err)
	}
	a, b := os.NewFile(uintptr(fds[0]), "in-process"), os.NewFile(uintptr(fds[1]), "in-process")
	defer a.Close() // FileConn duplicates the descriptor
	defer b.Close()
	ca, err := net.FileConn(a)
	if err != nil {
		return nil, nil, err
	}
	cb, err := net.FileConn(b)
	if err != nil {
		ca.Close()
		return nil, nil, err
	}
	return ca, cb, nil
}

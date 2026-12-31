package egress

import (
	"net"
	"sync"
	"sync/atomic"
)

// LimitListener returns ln with at most n accepted connections open at a
// time; the next ones wait to be accepted. Every connection of a sandbox
// costs the node two descriptors and memory shared with the other sandboxes.
func LimitListener(ln net.Listener, n int) *Limited {
	return &Limited{Listener: ln, slots: make(chan struct{}, n), done: make(chan struct{})}
}

// Limited is a listener with a limit.
type Limited struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
	open  atomic.Int64
}

// Open is how many of the accepted connections are open.
func (l *Limited) Open() int { return int(l.open.Load()) }

// Accept implements net.Listener.
func (l *Limited) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	l.open.Add(1)
	return &limitConn{Conn: c, release: sync.OnceFunc(func() { l.open.Add(-1); <-l.slots })}, nil
}

// Close implements net.Listener.
func (l *Limited) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// CloseWrite lets a tunnel end one direction at a time.
func (c *limitConn) CloseWrite() error {
	closeWrite(c.Conn)
	return nil
}

package egress

import (
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// memConn is one end of an in-memory connection: buffered, with deadlines and
// half-close, so that a fuzz target opens no sockets.
type memConn struct {
	r, w   *memPipe
	remote net.Addr
}

type memPipe struct {
	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte
	eof      bool // the writer is done
	gone     bool // the reader is done
	deadline time.Time
	timer    *time.Timer
	// busy, when set, ends the stream once the reader has waited for a while
	// with nothing going on: the sandbox of a fuzz target has said all it had.
	busy   func() bool
	unsaid bool // the writer is not that far yet: no stream ends
}

func newMemPipe() *memPipe {
	p := &memPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func memPair(aRemote, bRemote net.Addr) (a, b *memConn) {
	x, y := newMemPipe(), newMemPipe()
	return &memConn{r: x, w: y, remote: aRemote}, &memConn{r: y, w: x, remote: bRemote}
}

const (
	quietTick  = 2 * time.Millisecond
	quietTicks = 2  // with nothing in flight
	stuckTicks = 15 // with a request in flight, which may need more bytes
)

// endWhenQuiet is called with p.mu held.
func (p *memPipe) endWhenQuiet() (stop func()) {
	var t *time.Timer
	quiet, all := 0, 0
	stopped := false
	t = time.AfterFunc(quietTick, func() {
		busy := p.busy()
		p.mu.Lock()
		defer p.mu.Unlock()
		if stopped {
			return
		}
		if p.unsaid {
			t.Reset(quietTick)
			return
		}
		if all++; busy {
			quiet = 0
		} else {
			quiet++
		}
		if quiet >= quietTicks || all >= stuckTicks {
			p.eof = true
			p.cond.Broadcast()
			return
		}
		t.Reset(quietTick)
	})
	return func() { stopped = true; t.Stop() }
}

func (p *memPipe) read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy != nil && len(p.buf) == 0 && !p.eof {
		defer p.endWhenQuiet()()
	}
	for {
		switch {
		case p.gone:
			return 0, net.ErrClosed
		case !p.deadline.IsZero() && !time.Now().Before(p.deadline):
			return 0, os.ErrDeadlineExceeded
		case len(b) == 0:
			return 0, nil
		case len(p.buf) > 0:
			n := copy(b, p.buf)
			p.buf = p.buf[n:]
			return n, nil
		case p.eof:
			return 0, io.EOF
		}
		p.cond.Wait()
	}
}

func (p *memPipe) write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eof || p.gone {
		return 0, io.ErrClosedPipe
	}
	p.buf = append(p.buf, b...)
	p.cond.Broadcast()
	return len(b), nil
}

func (p *memPipe) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
	p.cond.Broadcast()
}

func (c *memConn) Read(b []byte) (int, error)  { return c.r.read(b) }
func (c *memConn) Write(b []byte) (int, error) { return c.w.write(b) }

func (c *memConn) CloseWrite() error {
	c.w.set(func() { c.w.eof = true })
	return nil
}

func (c *memConn) Close() error {
	c.r.set(func() { c.r.gone = true })
	return c.CloseWrite()
}

func (c *memConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *memConn) RemoteAddr() net.Addr             { return c.remote }
func (c *memConn) SetWriteDeadline(time.Time) error { return nil }
func (c *memConn) SetDeadline(t time.Time) error    { return c.SetReadDeadline(t) }

func (c *memConn) SetReadDeadline(t time.Time) error {
	c.r.set(func() {
		c.r.deadline = t
		if c.r.timer != nil {
			c.r.timer.Stop()
		}
		if !t.IsZero() {
			c.r.timer = time.AfterFunc(time.Until(t), func() { c.r.set(func() {}) })
		}
	})
	return nil
}

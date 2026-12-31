package handover

import (
	"net"
	"sync"
	"time"
)

// Pausable is a listener that can stop to accept for a while. Connections that
// come meanwhile wait in the queue of its socket, also for another process that
// has the same one.
type Pausable struct {
	net.Listener
	mu     sync.Mutex
	paused chan struct{} // nil while it accepts; closed when it does again
	closed chan struct{}
	once   sync.Once
}

// NewPausable wraps a TCP or Unix listener.
func NewPausable(ln net.Listener) *Pausable {
	return &Pausable{Listener: ln, closed: make(chan struct{})}
}

type deadliner interface{ SetDeadline(time.Time) error }

// Pause has Accept wait. What it returned until now is this process's.
func (p *Pausable) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused != nil {
		return
	}
	p.paused = make(chan struct{})
	if d, ok := p.Listener.(deadliner); ok {
		_ = d.SetDeadline(time.Unix(1, 0))
	}
}

// Resume has it accept again.
func (p *Pausable) Resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused == nil {
		return
	}
	if d, ok := p.Listener.(deadliner); ok {
		_ = d.SetDeadline(time.Time{})
	}
	close(p.paused)
	p.paused = nil
}

// Accept implements net.Listener.
func (p *Pausable) Accept() (net.Conn, error) {
	for {
		p.mu.Lock()
		paused := p.paused
		p.mu.Unlock()
		if paused != nil {
			select {
			case <-paused:
			case <-p.closed:
				return nil, net.ErrClosed
			}
			continue
		}
		c, err := p.Listener.Accept()
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			continue // paused; or it was, and accepts again
		}
		return c, err
	}
}

// Close implements net.Listener.
func (p *Pausable) Close() error {
	p.once.Do(func() { close(p.closed) })
	return p.Listener.Close()
}

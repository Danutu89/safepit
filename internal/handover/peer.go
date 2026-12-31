package handover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Peer is the link once the new process has taken over: both sides ask and
// tell, at any time.
type Peer struct {
	link *Link
	// answer is called for each question, in its own goroutine, and for each
	// thing told, in their order.
	answer func(m *Message) (any, error)

	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan *Message
	err     error

	done chan struct{}
}

const (
	kindAnswer = "answer"
	kindFailed = "failed"
)

// NewPeer starts to read from l. answer gets what the other side asks and tells.
func NewPeer(l *Link, answer func(m *Message) (any, error)) *Peer {
	p := &Peer{link: l, answer: answer, waiting: map[uint64]chan *Message{}, done: make(chan struct{})}
	go p.read()
	return p
}

// Done is closed when the link has ended: the other process is gone.
func (p *Peer) Done() <-chan struct{} { return p.done }

// Close ends the link.
func (p *Peer) Close() error { return p.link.Close() }

func (p *Peer) read() {
	defer close(p.done)
	for {
		m, err := p.link.Recv()
		if err != nil {
			p.mu.Lock()
			p.err = fmt.Errorf("handover: the other process is gone: %w", err)
			for id, c := range p.waiting {
				close(c)
				delete(p.waiting, id)
			}
			p.mu.Unlock()
			p.link.Close()
			return
		}
		switch {
		case m.Kind == kindAnswer || m.Kind == kindFailed:
			p.mu.Lock()
			c := p.waiting[m.ID]
			delete(p.waiting, m.ID)
			p.mu.Unlock()
			if c != nil {
				c <- m
			}
		case m.ID == 0:
			_, _ = p.answer(m)
		default:
			go func() {
				v, err := p.answer(m)
				if err != nil {
					_ = p.link.send(kindFailed, m.ID, err.Error(), nil)
					return
				}
				_ = p.link.send(kindAnswer, m.ID, v, nil)
			}()
		}
	}
}

// Tell says something that needs no answer.
func (p *Peer) Tell(kind string, v any) error { return p.link.Send(kind, v, nil) }

// ErrNoAnswer is a question that the other side did not answer in time.
var ErrNoAnswer = errors.New("handover: the other process does not answer")

// Ask says something and waits for the answer, which it decodes into v unless
// that is nil.
func (p *Peer) Ask(ctx context.Context, kind string, q, v any, limit time.Duration) error {
	c := make(chan *Message, 1)
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		return p.err
	}
	p.next++
	id := p.next
	p.waiting[id] = c
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiting, id)
		p.mu.Unlock()
	}()
	sent := make(chan error, 1)
	go func() { sent <- p.link.send(kind, id, q, nil) }() // it may block, if the other side doesn't read
	t := time.NewTimer(limit)
	defer t.Stop()
	for {
		select {
		case err := <-sent:
			if err != nil {
				return err
			}
			sent = nil
		case m, ok := <-c:
			if !ok {
				p.mu.Lock()
				defer p.mu.Unlock()
				return p.err
			}
			if m.Kind == kindFailed {
				var why string
				_ = json.Unmarshal(m.Data, &why)
				return fmt.Errorf("handover: the other process: %s", why)
			}
			if v == nil {
				return nil
			}
			return m.Into(v)
		case <-t.C:
			return ErrNoAnswer
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

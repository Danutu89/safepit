// Package openset counts what a gateway or a node has open, by kind, so that a
// stop can wait for it. A request counts until its handler returns, which for a
// connection that was hijacked (a terminal, a tunnel) is when that ends:
// http.Server.Shutdown doesn't wait for those.
package openset

import (
	"context"
	"maps"
	"sync"
)

// The kinds.
const (
	Exec     = "exec"     // commands
	Terminal = "terminal" // WebSockets to a terminal
	Tunnel   = "tunnel"   // to a port, also SSH
	Preview  = "preview"  // also WebSockets
	Desktop  = "desktop"  // with a link to it
	Relay    = "relay"    // what another replica sent through this one
	Other    = "other"    // creates, files, calls of MCP tools...
)

// Set is what is open. The zero value is empty.
type Set struct {
	mu       sync.Mutex
	kinds    map[string]int
	total    int
	commands int
	ended    chan struct{} // closed when something ends; nil while nobody waits
}

// Begin counts one more of kind until done, which may be called more than once.
// A command is what somebody waits for the end of: see WaitCommands.
func (s *Set) Begin(kind string, command bool) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kinds == nil {
		s.kinds = map[string]int{}
	}
	s.count(kind, command, 1)
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.count(kind, command, -1)
		if s.ended != nil {
			close(s.ended)
			s.ended = nil
		}
	})
}

func (s *Set) count(kind string, command bool, by int) {
	s.total += by
	if command {
		s.commands += by
	}
	if s.kinds[kind] += by; s.kinds[kind] == 0 {
		delete(s.kinds, kind)
	}
}

// Open is how many are open now, by kind. Kinds without any are left out.
func (s *Set) Open() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total == 0 {
		return map[string]int{}
	}
	return maps.Clone(s.kinds)
}

// Total is how many are open now.
func (s *Set) Total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// WaitClosed returns once nothing is open, or the error of ctx. It doesn't keep
// anything new from beginning.
func (s *Set) WaitClosed(ctx context.Context) error {
	return s.wait(ctx, func() bool { return s.total == 0 })
}

// WaitCommands is WaitClosed for the commands alone.
func (s *Set) WaitCommands(ctx context.Context) error {
	return s.wait(ctx, func() bool { return s.commands == 0 })
}

func (s *Set) wait(ctx context.Context, over func() bool) error {
	for {
		s.mu.Lock()
		if over() {
			s.mu.Unlock()
			return nil
		}
		if s.ended == nil {
			s.ended = make(chan struct{})
		}
		ended := s.ended
		s.mu.Unlock()
		select {
		case <-ended:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

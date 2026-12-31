package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

// newConnWait is how long a stop waits for the first request on a connection that
// was only just opened. http.Server.Shutdown would close it without an answer.
const newConnWait = 5 * time.Second

// connStates knows the connections of clients that are at a request, or did not
// send one yet.
type connStates struct {
	mu     sync.Mutex
	opened map[net.Conn]time.Time // without a request yet
	active map[net.Conn]struct{}
	idle   map[net.Conn]struct{} // kept by the client for its next request
}

// note is an http.Server.ConnState.
func (c *connStates) note(conn net.Conn, st http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opened == nil {
		c.opened, c.active, c.idle = map[net.Conn]time.Time{}, map[net.Conn]struct{}{}, map[net.Conn]struct{}{}
	}
	delete(c.opened, conn)
	delete(c.active, conn)
	delete(c.idle, conn)
	switch st {
	case http.StateNew:
		c.opened[conn] = time.Now()
	case http.StateActive:
		c.active[conn] = struct{}{}
	case http.StateIdle:
		c.idle[conn] = struct{}{}
	}
}

// any reports whether a client has a connection at all, which may bring a request.
func (c *connStates) any() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.opened)+len(c.active)+len(c.idle) > 0
}

// expecting reports whether a new connection may still bring its first request.
func (c *connStates) expecting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, at := range c.opened {
		if time.Since(at) < newConnWait {
			return true
		}
	}
	return false
}

// answering reports whether a request is being read or answered. It counts from
// its first byte to the last one of its answer, and so longer than in
// gateway.Open. Connections that were hijacked are not in here.
func (c *connStates) answering() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.active) > 0
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// closePorts has nobody get in any more. What was accepted is still served.
func (a *App) closePorts() {
	for _, ln := range a.ports {
		ln.Close()
	}
	a.stopPreviewDNS()
}

func (a *App) stopPreviewDNS() {
	if a.stopDNS != nil {
		a.stopDNS()
	}
}

// shutdown is srv.Shutdown for a server whose port closePorts may have closed.
func shutdown(ctx context.Context, srv *http.Server) error {
	err := srv.Shutdown(ctx)
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// drainReplica lets a gateway with --ha end without cutting anything, as long as
// ctx lasts: the others take over first. See gateway/draining.go.
//
// With the node in the same process only commands are waited for, as without
// --ha: until the node goes, no other process can have its sandboxes.
func (a *App) drainReplica(ctx context.Context) error {
	own := ""
	if a.Node != nil {
		own = a.Node.ID()
	}
	others := a.Gateway.StartDraining(ctx, own)
	if a.Node != nil {
		a.stopReaper()
		a.Node.Leave(ctx)
	}
	if others {
		sleep(ctx, a.drainDelay)
	}
	a.Gateway.HandOver(ctx, others)
	a.closePorts()

	wait, more := a.Gateway.WaitClosed, func() bool { return a.conns.expecting() || a.conns.answering() }
	if a.Node != nil {
		defer a.stopNode()
		if err := a.Node.Drain(ctx); err != nil {
			return err
		}
		wait, more = a.Gateway.WaitCommands, a.conns.expecting
	}
	for {
		if err := wait(ctx); err != nil {
			return err
		}
		if !more() {
			break
		}
		if sleep(ctx, 5*time.Millisecond); ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if a.Node == nil {
		a.Gateway.LeaveCluster(ctx)
	}
	return nil
}

// drainNode lets the commands on a node without a gateway finish.
func (a *App) drainNode(ctx context.Context) error {
	defer a.stopNode()
	a.stopReaper()
	a.Node.Leave(ctx)
	err := a.Node.Drain(ctx)
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), cutGrace)
	defer cancel()
	a.Node.CloseTunnels(grace)
	return err
}

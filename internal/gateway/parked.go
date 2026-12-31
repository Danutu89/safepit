package gateway

import (
	"context"
	"net"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// goneAfter is how long a node may leave the gateway without a parked tunnel
// before it counts as gone. A node opens another one for each that is taken: that
// is up to five round trips with TLS, and its pause after a failure is 2 s at
// most.
const goneAfter = 5 * time.Second

// look closes the parked tunnels that the node, or what is in between, has
// ended. Nobody reads from a parked tunnel, so without it only a request that is
// sent into one finds out. It reports whether the last ones went that way.
func (nc *nodeConn) look() bool {
	if nc.pool == nil {
		return false // called directly
	}
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	if nc.closed {
		return false
	}
	ended := false
	for range len(nc.pool) {
		select {
		case c := <-nc.pool:
			if tunnelEnded(c) {
				c.Close()
				ended = true
			} else {
				nc.pool <- c // there is room: who parks waits for parkMu
			}
		default: // a request was faster
		}
	}
	if len(nc.pool) > 0 {
		return false
	}
	if nc.emptySince.IsZero() {
		nc.emptySince = time.Now()
	}
	nc.cut = nc.cut || ended
	return ended
}

// away reports whether other nodes are better for something new: this one ended
// all its tunnels and has not opened another yet, or it is gone.
func (nc *nodeConn) away() bool {
	nc.parkMu.Lock()
	cut := nc.cut && len(nc.pool) == 0
	nc.parkMu.Unlock()
	return cut || nc.gone()
}

// busy reports whether the tunnels of the node are all in use, so that the next
// one is worth a wait.
func (nc *nodeConn) busy() bool {
	nc.parkMu.Lock()
	had := nc.had && len(nc.pool) == 0 && !nc.closed
	nc.parkMu.Unlock()
	return had && !nc.away()
}

// gone reports whether the node had no tunnel for goneAfter, by the last look.
// It may still come back.
func (nc *nodeConn) gone() bool {
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	return len(nc.pool) == 0 && !nc.emptySince.IsZero() && time.Since(nc.emptySince) >= goneAfter
}

// tunnelEnded reports whether the other end of c will send nothing more. It
// takes nothing out of c.
func tunnelEnded(c net.Conn) bool {
	for {
		switch v := c.(type) {
		case *net.TCPConn:
			return tcpEnded(v)
		case *bufConn:
			c = v.Conn
		case interface{ NetConn() net.Conn }: // TLS
			c = v.NetConn()
		default:
			return false
		}
	}
}

// choose picks a node for something new with pick, which is Pick or PickFork over
// the nodes that connected reports. One that is away comes last: only when no
// other one fits is it worth the wait.
func (s *Server) choose(ctx context.Context, pick func(connected func(id string) bool) (store.Node, error)) (store.Node, error) {
	known := map[string]bool{}
	connected := func(id string) bool {
		yes, ok := known[id]
		if !ok {
			yes = s.nodeConnected(ctx, id)
			known[id] = yes
		}
		return yes
	}
	for range 3 {
		n, err := pick(func(id string) bool { return connected(id) && !s.nodeAway(ctx, id) })
		if err != nil {
			break
		}
		nc, ok := s.nodes.get(n.ID)
		if !ok || !nc.look() {
			return n, nil
		}
		// It left since the last sync, and others may have left with it.
		for _, nc := range s.nodes.all() {
			nc.look()
		}
	}
	return pick(connected)
}

// nodeAway reports whether the node id is away, here and by what the other
// replicas say.
func (s *Server) nodeAway(ctx context.Context, id string) bool {
	nc, ok := s.nodes.get(id)
	return ok && nc.away() && (!s.ha || s.relayConnFor(ctx, id, true) == nil)
}

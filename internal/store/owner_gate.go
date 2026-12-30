package store

import (
	"context"
	"database/sql"
	"sync"
)

// ownerConns is how many connections the transactions of one owner that wait
// for ownerLock may take in this process: one has the lock and the next one
// already waits for it in the database, so that nothing is lost between them.
// Without a bound, a burst of creates of one owner takes all pgMaxConns, to
// wait there one behind the other, and nobody else gets one.
const ownerConns = 2

// ownerGate lets ownerConns at a time through for each owner, in the order they
// came. An owner takes memory only while somebody is in or waits. It bounds
// connections and nothing else: the limits hold because of ownerLock, which
// other gateways take too.
type ownerGate struct {
	mu     sync.Mutex
	owners map[string]*ownerPlaces
}

type ownerPlaces struct {
	taken chan struct{} // who waits to send is served first come, first served
	users int           // in and waiting, guarded by ownerGate.mu
}

// enter waits for a place of owner and returns what gives it back. It must come
// before the caller takes a connection: one who had one and waited here would
// hold up those who are in.
func (g *ownerGate) enter(ctx context.Context, owner string) (leave func(), err error) {
	g.mu.Lock()
	p := g.owners[owner]
	if p == nil {
		if g.owners == nil {
			g.owners = map[string]*ownerPlaces{}
		}
		p = &ownerPlaces{taken: make(chan struct{}, ownerConns)}
		g.owners[owner] = p
	}
	p.users++
	g.mu.Unlock()
	done := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if p.users--; p.users == 0 {
			delete(g.owners, owner)
		}
	}
	select {
	case p.taken <- struct{}{}:
		return func() { <-p.taken; done() }, nil
	case <-ctx.Done():
		done()
		return nil, ctx.Err()
	}
}

// ownerTx is withTx for what takes the ownerLock of owner. SQLite has one
// connection for all writes: there is nothing to share out.
func (s *SQL) ownerTx(ctx context.Context, owner string, fn func(*sql.Tx) error) error {
	if s.pg {
		leave, err := s.gate.enter(ctx, owner)
		if err != nil {
			return err
		}
		defer leave()
	}
	return s.withTx(ctx, fn)
}

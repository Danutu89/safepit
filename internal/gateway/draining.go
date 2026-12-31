package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// A replica that is replaced drains (app.Shutdown): it says so, goes on serving
// until the load balancer has noticed, hands its nodes over to the other
// replicas, and stays until the last of what it has is over. The steps are
// StartDraining, HandOver, WaitClosed and LeaveCluster.

const (
	// moveNodesEvery is how often a replica that leaves looks whether another
	// one can reach its nodes by now.
	moveNodesEvery = 50 * time.Millisecond
	// moveNodeWait is how long a request waits for that. It is as long as one for
	// a tunnel, see nodeConn.take.
	moveNodeWait = 10 * time.Second
	// relayLinger is how long after its last tunnel a replica still takes what
	// others send through its relay: they may have looked for the node just before.
	relayLinger = time.Second
	// loopsEnd bounds the wait for the loops, whose work may hang on a node.
	loopsEnd = 5 * time.Second
)

// handover is what a replica that drains is at.
type handover struct {
	draining atomic.Bool   // /readyz says so
	leaving  chan struct{} // closed once other replicas take over
	leave    sync.Once
	mu       sync.Mutex
	ownNode  string    // the node in this process: no other replica gets to it
	movedAt  time.Time // when the last tunnels were given up
}

// Draining reports whether StartDraining was called.
func (s *Server) Draining() bool { return s.handover.draining.Load() }

func (s *Server) isLeaving() bool {
	select {
	case <-s.handover.leaving:
		return true
	default:
		return false
	}
}

// StartDraining has /readyz answer 503 and tells the other replicas, which from
// then on send here only what no other one can do. Everything is still served.
// ownNode is the node in this process, if there is one. It reports whether
// another replica is there to take over.
func (s *Server) StartDraining(ctx context.Context, ownNode string) (others bool) {
	s.handover.mu.Lock()
	s.handover.ownNode = ownNode
	s.handover.mu.Unlock()
	s.handover.draining.Store(true)
	if !s.ha {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Without a row the next heartbeat makes one, which says it too.
	if err := s.replicaStore.DrainReplica(ctx, s.replicaID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("ha: the other replicas don't know that this one drains", "err", err)
	}
	live, err := s.replicaStore.ListReplicas(ctx, time.Now().UTC().Add(-replicaTTL))
	if err != nil {
		s.log.Warn("ha: list replicas failed", "err", err)
		return true // to wait for nothing is better than to cut something
	}
	for _, rt := range live {
		if rt.ID != s.replicaID && !rt.Draining {
			return true
		}
	}
	return false
}

// HandOver gives up the lease and ends what this replica starts by itself. With
// others it also moves the nodes: their tunnels that nobody uses are closed, and
// they dial another replica. The port has to close now. What is under way goes on.
func (s *Server) HandOver(ctx context.Context, others bool) {
	s.loopCancel()
	if !s.ha {
		return
	}
	if others {
		s.handover.leave.Do(func() {
			close(s.handover.leaving)
			go s.moveNodes()
		})
	}
	t := time.NewTimer(loopsEnd)
	defer t.Stop()
	select {
	case <-s.leaseGone:
	case <-t.C:
	case <-ctx.Done():
	}
}

// moveNodes gives up each node once another replica has a tunnel of it. Until
// then one is kept for the requests that still come, unless somebody takes it.
func (s *Server) moveNodes() {
	s.handover.mu.Lock()
	own := s.handover.ownNode
	s.handover.mu.Unlock()
	for {
		began, moved := time.Now(), false
		for _, nc := range s.nodes.all() {
			if nc.pool == nil || nc.id == own || nc.isClosed() {
				continue
			}
			if s.stayingRelay(s.baseCtx, nc.id) == nil {
				nc.keepOne()
				continue
			}
			nc.close()
			moved = true
		}
		if moved {
			ctx, cancel := context.WithTimeout(s.baseCtx, 5*time.Second)
			s.syncRoutesNow(ctx)
			cancel()
			s.handover.mu.Lock()
			s.handover.movedAt = time.Now()
			s.handover.mu.Unlock()
		}
		select {
		case <-s.baseCtx.Done():
			return
		case <-time.After(max(moveNodesEvery, time.Since(began))):
		}
	}
}

// refusesTunnel reports whether a node has to open its tunnels elsewhere.
func (s *Server) refusesTunnel(nodeID string) bool {
	if !s.isLeaving() {
		return false
	}
	s.handover.mu.Lock()
	defer s.handover.mu.Unlock()
	return nodeID != s.handover.ownNode
}

// awaitMoved waits until another replica can reach the nodes that only this one
// has tunnels of. They get as long as a request waits: a node that is gone does
// not hold the replica up.
func (s *Server) awaitMoved(ctx context.Context) {
	s.handover.mu.Lock()
	own := s.handover.ownNode
	s.handover.mu.Unlock()
	limit := time.After(moveNodeWait)
	for {
		left := false
		for id := range s.localRoutes() {
			left = left || id != own
		}
		if !left {
			return
		}
		select {
		case <-limit:
			s.log.Warn("ha: no other replica has the nodes of this one yet")
			return
		case <-ctx.Done():
			return
		case <-time.After(moveNodesEvery):
		}
	}
}

// LeaveCluster removes the replica's row, so that nobody sends it anything more,
// and ends its relay once that has nothing left, or when ctx ends. Close does the
// rest. When others take over they have the nodes by then.
func (s *Server) LeaveCluster(ctx context.Context) {
	if !s.ha || ctx.Err() != nil {
		return
	}
	if s.isLeaving() {
		s.awaitMoved(ctx)
	}
	s.keepCancel()
	select {
	case <-s.keeperGone:
	case <-ctx.Done():
		return
	}
	if err := s.replicaStore.DeleteReplica(ctx, s.replicaID); err != nil {
		s.log.Warn("ha: delete replica row failed", "err", err)
	}
	s.handover.mu.Lock()
	moved := s.handover.movedAt
	s.handover.mu.Unlock()
	if !moved.IsZero() {
		select {
		case <-time.After(time.Until(moved.Add(relayLinger))):
		case <-ctx.Done():
		}
	}
	if s.relaySrv != nil && s.WaitClosed(ctx) == nil {
		s.relaySrv.Shutdown(ctx)
		if s.cfg.RelaySocket != "" {
			os.Remove(s.cfg.RelaySocket)
		}
	}
}

// lastAnswer has the client of a replica that drains open its next connection
// elsewhere.
func (s *Server) lastAnswer(w http.ResponseWriter, r *http.Request) {
	if s.Draining() && r.Header.Get("Upgrade") == "" {
		w.Header().Set("Connection", "close") // over HTTP/2 it becomes a GOAWAY
	}
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.Draining() {
		writeJSON(w, http.StatusServiceUnavailable, health{Status: "draining", Version: version.Version})
		return
	}
	writeJSON(w, http.StatusOK, health{Status: "ok", Version: version.Version})
}

// stayingRelay is relayConnFor over the replicas that don't drain.
func (s *Server) stayingRelay(ctx context.Context, nodeID string) *nodeConn {
	return s.relayConn(ctx, nodeID, func(rt store.Replica) bool { return !rt.Draining })
}

// dropParked closes the tunnels that nobody uses: the node opens others.
func (nc *nodeConn) dropParked() {
	if t, ok := nc.client.Transport.(interface{ CloseIdleConnections() }); ok {
		t.CloseIdleConnections()
	}
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	for {
		select {
		case c := <-nc.pool:
			c.Close()
		default:
			return
		}
	}
}

// keepOne closes all parked tunnels but one.
func (nc *nodeConn) keepOne() {
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	for len(nc.pool) > 1 {
		select {
		case c := <-nc.pool:
			c.Close()
		default:
			return
		}
	}
}

// awaitRelay is stayingRelay that waits until there is one, nil when there is
// none after moveNodeWait.
func (s *Server) awaitRelay(ctx context.Context, nodeID string) *nodeConn {
	ctx, cancel := context.WithTimeout(ctx, moveNodeWait)
	defer cancel()
	for {
		if nc := s.stayingRelay(ctx, nodeID); nc != nil {
			return nc
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.baseCtx.Done():
			return nil
		case <-time.After(moveNodesEvery):
		}
	}
}

// keptBody is the body of a request that may be sent once more: until release,
// a Close waits.
type keptBody struct {
	io.ReadCloser
	mu           sync.Mutex
	kept, closed bool
}

func (b *keptBody) Close() error {
	b.mu.Lock()
	b.closed = true
	kept := b.kept
	b.mu.Unlock()
	if kept {
		return nil
	}
	return b.ReadCloser.Close()
}

func (b *keptBody) release() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.kept = false
	closed := b.closed
	b.mu.Unlock()
	if closed {
		b.ReadCloser.Close()
	}
}

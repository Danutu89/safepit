package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/store"
)

// The relay between replicas is a Unix socket (cluster.go), or TLS over TCP for
// replicas on different hosts. Both serve the same paths. On the network the
// certificates of cluster.RelayIdentity say who calls, and the cluster secret
// is never sent.

const (
	// relayPing answers 204 to a replica that asks whether this one is there.
	relayPing = "/ping"
	// relayPingTimeout bounds that question, with the connection it may need.
	relayPingTimeout = 2 * time.Second
	// relayDialTimeout bounds a connection and its TLS handshake.
	relayDialTimeout = 5 * time.Second
	// relayWarnEvery is how often a replica that can't be reached is logged.
	relayWarnEvery = 10 * time.Second
)

// RelayKeepAlive finds a host that went away without closing its connections,
// in about the time in which its row in the replicas table gets too old.
var RelayKeepAlive = net.KeepAliveConfig{Enable: true, Idle: 4 * time.Second, Interval: 2 * time.Second, Count: 3}

// setupRelay decides who this replica is for the others. It fails for a network
// relay that could not work or would not be safe.
func (s *Server) setupRelay() error {
	s.replicaID, s.clusterSecret = s.cfg.ReplicaID, s.cfg.ClusterSecret
	if s.replicaID == "" {
		s.replicaID = newReplicaID()
	}
	if s.clusterSecret == "" {
		s.clusterSecret = randomToken("")
	}
	id, err := cluster.NewRelayIdentity(s.clusterSecret, s.replicaID)
	if s.cfg.RelayAdvertise == "" {
		// Without one, this replica only can't call those on the network.
		s.relayID, s.relayAddr = id, s.cfg.RelaySocket
		return nil
	}
	if err != nil {
		return fmt.Errorf("ha: %w", err)
	}
	if s.cfg.RelayListener == nil {
		return errors.New("ha: a relay address without a listener")
	}
	if err := cluster.CheckRelayHostPort(s.cfg.RelayAdvertise); err != nil {
		return fmt.Errorf("ha: relay address %q: %w", s.cfg.RelayAdvertise, err)
	}
	s.relayID, s.relayAddr, s.relayNetwork = id, cluster.RelayAddr(s.cfg.RelayAdvertise), true
	return nil
}

// relayPeer is another replica on the network. Everything sent to it shares its
// connections.
type relayPeer struct {
	id, hostport string
	transport    *http.Transport

	mu       sync.Mutex
	conns    map[*relayPeerConn]struct{}
	warnedAt time.Time
}

// relayPeerConn is a TCP connection that its peer knows of while it is open.
type relayPeerConn struct {
	net.Conn
	peer *relayPeer
}

func (c *relayPeerConn) Close() error {
	c.peer.mu.Lock()
	delete(c.peer.conns, c)
	c.peer.mu.Unlock()
	return c.Conn.Close()
}

func newRelayPeer(self *cluster.RelayIdentity, id, hostport string) *relayPeer {
	p := &relayPeer{id: id, hostport: hostport, conns: map[*relayPeerConn]struct{}{}}
	conf := self.ClientConfig(id)
	p.transport = &http.Transport{
		Proxy: nil,
		// The URLs say http, so that what follows is HTTP/1.1, which carries
		// upgrades; the connection is TLS before anything is sent on it.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return p.dial(ctx, conf)
		},
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     60 * time.Second,
	}
	return p
}

// dial opens a connection on which both replicas have proved who they are.
func (p *relayPeer) dial(ctx context.Context, conf *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	raw, err := (&net.Dialer{KeepAliveConfig: RelayKeepAlive}).DialContext(ctx, "tcp", p.hostport)
	if err != nil {
		return nil, err
	}
	c := &relayPeerConn{Conn: raw, peer: p}
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.mu.Unlock()
	t := tls.Client(c, conf)
	if err := t.HandshakeContext(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return t, nil
}

// closeAll ends every connection to the replica, also those in use.
func (p *relayPeer) closeAll() {
	p.transport.CloseIdleConnections()
	p.mu.Lock()
	conns := make([]*relayPeerConn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// ping asks the replica whether it is there: over a connection that is already
// open when there is one, else over a new one, which proves who it is.
func (p *relayPeer) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, relayPingTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://relay"+relayPing, nil)
	if err != nil {
		return err
	}
	resp, err := p.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusNoContent {
		return errors.New(resp.Status)
	}
	return nil
}

// warn logs why the replica can't be used, not at every request.
func (p *relayPeer) warn(log *slog.Logger, err error) {
	p.mu.Lock()
	now := time.Now()
	quiet := now.Sub(p.warnedAt) < relayWarnEvery
	if !quiet {
		p.warnedAt = now
	}
	p.mu.Unlock()
	if !quiet {
		log.Warn("ha: relay to another replica failed", "replica", p.id, "addr", p.hostport, "err", err)
	}
}

// networkPeer returns the replica of a network relay. ok is false for a replica
// on a Unix socket.
func (s *Server) networkPeer(rt store.Replica) (p *relayPeer, ok bool, err error) {
	hostport, ok, err := cluster.ParseRelayAddr(rt.InternalAddr)
	if !ok || err != nil {
		return nil, ok, err
	}
	if s.relayID == nil {
		return nil, true, fmt.Errorf("the cluster secret of this replica is shorter than %d bytes", cluster.MinRelaySecret)
	}
	key := relayPeerKey(rt)
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	if p := s.relayPeers[key]; p != nil {
		return p, true, nil
	}
	p = newRelayPeer(s.relayID, rt.ID, hostport)
	s.relayPeers[key] = p
	return p, true, nil
}

func relayPeerKey(rt store.Replica) string { return rt.ID + "|" + rt.InternalAddr }

// replicaReachable reports whether requests can be relayed to rt now.
func (s *Server) replicaReachable(ctx context.Context, rt store.Replica) bool {
	p, network, err := s.networkPeer(rt)
	if !network {
		return rt.InternalAddr != "" && unixDialable(rt.InternalAddr)
	}
	if err != nil {
		s.log.WarnContext(ctx, "ha: relay to another replica failed", "replica", rt.ID, "err", err)
		return false
	}
	if err := p.ping(ctx); err != nil {
		if ctx.Err() == nil {
			p.warn(s.log, err)
		}
		return false
	}
	return true
}

// tellReplica makes one call to the relay of another replica and returns its
// status code.
func (s *Server) tellReplica(ctx context.Context, rt store.Replica, method, path string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://relay"+path, nil)
	if err != nil {
		return 0, err
	}
	var t *http.Transport
	p, network, err := s.networkPeer(rt)
	switch {
	case err != nil:
		return 0, err
	case network:
		t = p.transport
	default:
		t = unixTransport(rt.InternalAddr)
		defer t.CloseIdleConnections()
		req.Header.Set(headerClusterSecret, s.clusterSecret)
	}
	resp, err := t.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// dropDeadPeers ends the connections to the replicas on the network that are
// gone: without a live row, and without an answer. A host that disappears does
// not close its connections, and requests would wait on them. The row alone
// proves nothing: a replica that shuts down deletes it before its last requests
// end, and all rows get old while the database is away.
func (s *Server) dropDeadPeers(ctx context.Context) {
	s.relayMu.Lock()
	peers := make(map[string]*relayPeer, len(s.relayPeers))
	for k, p := range s.relayPeers {
		peers[k] = p
	}
	s.relayMu.Unlock()
	if len(peers) == 0 {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, relayPingTimeout)
	defer cancel()
	live, err := s.replicaStore.ListReplicas(lctx, time.Now().UTC().Add(-replicaTTL))
	if err != nil {
		return
	}
	for _, rt := range live {
		delete(peers, relayPeerKey(rt))
	}
	var wg sync.WaitGroup
	for key, p := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.ping(ctx) == nil || ctx.Err() != nil {
				return
			}
			s.relayMu.Lock()
			delete(s.relayPeers, key)
			for k, nc := range s.relayConns {
				if nc.peer == p {
					delete(s.relayConns, k)
				}
			}
			s.relayMu.Unlock()
			p.closeAll()
			s.log.InfoContext(ctx, "ha: replica is gone, its connections are closed", "replica", p.id)
		}()
	}
	wg.Wait()
}

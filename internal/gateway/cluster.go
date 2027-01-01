package gateway

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/transport"
	"github.com/Danutu89/safepit/internal/version"
)

// Cluster (gateway HA) constants. Replicas heartbeat every 2 s and are
// considered live for 10 s; node routes are fresh for 10 s; the reaper lease
// lives 15 s and is renewed every 5 s.
const (
	replicaHeartbeatInterval = 2 * time.Second
	replicaTTL               = 10 * time.Second
	routeTTL                 = 10 * time.Second
	reaperLeaseName          = "reaper"
	reaperLeaseTTL           = 15 * time.Second
	reaperLeaseRenew         = 5 * time.Second
	leaseTickInterval        = 500 * time.Millisecond
	ratePruneEvery           = 10 * time.Second
)

// ReplicaTTL is how long a replica counts as running after its last heartbeat.
const ReplicaTTL = replicaTTL

// headerClusterSecret authenticates replica-to-replica relay calls.
const headerClusterSecret = "X-Safepit-Cluster-Secret"

// ReplicaID returns this process's replica id (empty when not HA).
func (s *Server) ReplicaID() string { return s.replicaID }

// Region is the region of the installation, "" without one.
func (s *Server) Region() string { return s.cfg.Region }

// IsLeader reports whether this replica currently holds the reaper lease.
func (s *Server) IsLeader() bool { return s.leader.Load() }

// newReplicaID returns a short random id (safe in a Unix socket path).
func newReplicaID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "r" + hex.EncodeToString(b)
}

// ---- replica lifecycle ----

// startCluster starts the HA background loops and the relay listener. Called
// from New when cfg.HA is set.
func (s *Server) startCluster() {
	now := time.Now().UTC()
	s.startedAt = now
	if s.cfg.RelayListener != nil {
		s.relaySrv = &http.Server{Handler: s.relayHandler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
		ln := s.cfg.RelayListener
		if s.relayNetwork {
			ln = tls.NewListener(ln, s.relayID.ServerConfig())
			// Anybody on the network can make a handshake fail. The replica that
			// calls logs why its own did.
			s.relaySrv.ErrorLog = slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)
		}
		go s.relaySrv.Serve(ln)
	}
	s.wg.Add(3)
	go func() { defer s.wg.Done(); defer close(s.keeperGone); s.replicaKeeper() }()
	keeping := make(chan struct{})
	go func() {
		defer s.wg.Done()
		defer close(keeping)
		s.leaseKeeper()
		s.leader.Store(false) // the reaper begins nothing more
	}()
	go func() {
		defer s.wg.Done()
		defer close(s.leaseGone)
		s.reaperLoopHA()
		<-keeping
		s.releaseLease()
	}()
}

func (s *Server) releaseLease() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.leaseStore.ReleaseLease(ctx, reaperLeaseName, s.replicaID); err != nil {
		s.log.WarnContext(ctx, "ha: release lease failed", "err", err)
	}
}

// stopCluster stops the HA loops, releases the lease, removes the replica
// row, closes the relay listener/socket and cached relay connections.
func (s *Server) stopCluster() {
	// Wait for the loops to notice cancellation (a reaper tick in flight is
	// cancelled through the server context).
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.leader.Store(false)
	if s.leaseStore != nil {
		if err := s.leaseStore.ReleaseLease(ctx, reaperLeaseName, s.replicaID); err != nil {
			s.log.WarnContext(ctx, "ha: release lease failed", "err", err)
		}
	}
	if s.replicaStore != nil {
		if err := s.replicaStore.DeleteReplica(ctx, s.replicaID); err != nil {
			s.log.WarnContext(ctx, "ha: delete replica row failed", "err", err)
		}
	} else if s.routeStore != nil {
		s.routeStore.DeleteNodeRoutes(ctx, s.replicaID)
	}
	if s.relaySrv != nil {
		s.relaySrv.Close()
	}
	if s.cfg.RelaySocket != "" {
		os.Remove(s.cfg.RelaySocket)
	}
	s.relayMu.Lock()
	for k, nc := range s.relayConns {
		nc.close()
		delete(s.relayConns, k)
	}
	for k, p := range s.relayPeers {
		p.closeAll()
		delete(s.relayPeers, k)
	}
	s.relayMu.Unlock()
}

func (s *Server) replicaKeeper() {
	ctx, cancel := context.WithTimeout(s.keepCtx, 5*time.Second)
	s.registerReplica(ctx)
	cancel()
	t := time.NewTicker(replicaHeartbeatInterval)
	defer t.Stop()
	var ratesPruned time.Time
	for {
		select {
		case <-s.keepCtx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(s.keepCtx, 5*time.Second)
			now := time.Now().UTC()
			if err := s.replicaStore.HeartbeatReplica(ctx, s.replicaID, now); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					s.registerReplica(ctx)
				} else if s.keepCtx.Err() == nil {
					s.log.WarnContext(ctx, "ha: replica heartbeat failed", "err", err)
				}
			}
			s.syncRoutes(ctx, now)
			if s.rateStore != nil && now.Sub(ratesPruned) >= ratePruneEvery {
				ratesPruned = now
				if err := s.rateStore.PruneRates(ctx, now, s.rateWindow); err != nil && s.keepCtx.Err() == nil {
					s.log.WarnContext(ctx, "ha: old windows of the rate limit not deleted, will retry", "err", err)
				}
			}
			cancel()
			s.dropDeadPeers(s.keepCtx)
		}
	}
}

func (s *Server) registerReplica(ctx context.Context) {
	now := time.Now().UTC()
	err := s.replicaStore.RegisterReplica(ctx, store.Replica{
		ID:           s.replicaID,
		InternalAddr: s.relayAddr,
		StartedAt:    s.startedAt,
		HeartbeatAt:  now,
		Draining:     s.Draining(),
		Version:      version.Version,
		Host:         s.cfg.Host,
		Instance:     s.cfg.Instance,
	}, now.Add(-replicaTTL))
	if err != nil {
		if s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "ha: register replica failed", "err", err)
		}
		return
	}
	// The routes went with the old row (if any): write them again.
	s.routesSyncMu.Lock()
	s.lastRoutesAt = time.Time{}
	s.routesSyncMu.Unlock()
	s.syncRoutes(ctx, now)
	s.openReqs.again() // so did these
}

func (s *Server) leaseKeeper() {
	t := time.NewTicker(leaseTickInterval)
	defer t.Stop()
	var lastRenew time.Time
	for {
		select {
		case <-s.loopCtx.Done():
			return
		case now := <-t.C:
			ctx, cancel := context.WithTimeout(s.loopCtx, 3*time.Second)
			if s.leader.Load() {
				if now.Sub(lastRenew) > reaperLeaseTTL {
					// We could not renew for a full TTL: stop acting as leader.
					s.leader.Store(false)
					s.log.WarnContext(ctx, "ha: reaper lease expired locally, stopped leading")
				} else if now.Sub(lastRenew) >= reaperLeaseRenew {
					ok, err := s.leaseStore.RenewLease(ctx, reaperLeaseName, s.replicaID, reaperLeaseTTL, now)
					if err != nil {
						if s.loopCtx.Err() == nil {
							s.log.WarnContext(ctx, "ha: renew reaper lease failed", "err", err)
						}
					} else if !ok {
						s.leader.Store(false)
						s.log.WarnContext(ctx, "ha: reaper lease lost")
					} else {
						lastRenew = now
					}
				}
			} else {
				ok, err := s.leaseStore.AcquireLease(ctx, reaperLeaseName, s.replicaID, reaperLeaseTTL, now)
				if err != nil {
					if s.loopCtx.Err() == nil {
						s.log.WarnContext(ctx, "ha: acquire reaper lease failed", "err", err)
					}
				} else if ok {
					s.leader.Store(true)
					lastRenew = now
					s.log.InfoContext(ctx, "ha: acquired reaper lease", "replica", s.replicaID)
				}
			}
			cancel()
		}
	}
}

// reaperLoopHA runs the timeout reaper only while this replica holds the
// leader lease.
func (s *Server) reaperLoopHA() {
	interval := s.cfg.ReaperInterval
	if interval <= 0 {
		<-s.loopCtx.Done()
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	r := newReaping(s.leader.Load)
	defer r.wg.Wait() // baseCtx has ended
	for {
		select {
		case <-s.loopCtx.Done():
			return
		case now := <-t.C:
			if s.leader.Load() {
				s.reapRound(r, now)
			}
		}
	}
}

// ---- node routes ----

// localRoutes snapshots the tunnel-mode nodes this replica has tunnels of (node
// id -> how many are parked, 0 = all are in use and a request waits for the next).
func (s *Server) localRoutes() map[string]int {
	s.nodes.mu.Lock()
	defer s.nodes.mu.Unlock()
	out := map[string]int{}
	for id, nc := range s.nodes.nodes {
		if nc.pool == nil || nc.isClosed() {
			continue // direct mode: reachable from every replica; or given up
		}
		if n := len(nc.pool); n > 0 || nc.busy() {
			out[id] = n
		}
	}
	return out
}

// noteTunnel records a route row as soon as this replica parks the first
// tunnel connection for a node, so other replicas can relay to it without
// waiting for the periodic route sync.
func (s *Server) noteTunnel(nodeID string) {
	s.routesMu.Lock()
	known := s.routesKnown[nodeID]
	s.routesMu.Unlock()
	if known {
		return
	}
	if _, ok := s.localRoutes()[nodeID]; !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s.syncRoutesNow(ctx)
}

// syncRoutes writes this replica's route map when it changed since last time,
// and often enough that unchanged rows never look older than routeTTL to the
// other replicas.
func (s *Server) syncRoutes(ctx context.Context, now time.Time) {
	s.routesSyncMu.Lock()
	defer s.routesSyncMu.Unlock()
	routes := s.localRoutes()
	if routesEqual(routes, s.lastRoutes) && (len(routes) == 0 || now.Sub(s.lastRoutesAt) < routeTTL/3) {
		return
	}
	if err := s.routeStore.ReplaceNodeRoutes(ctx, s.replicaID, routes, now); err != nil {
		if s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "ha: sync node routes failed", "err", err)
		}
		return
	}
	s.lastRoutes, s.lastRoutesAt = routes, now
	s.routesMu.Lock()
	s.routesKnown = map[string]bool{}
	for id := range routes {
		s.routesKnown[id] = true
	}
	s.routesMu.Unlock()
}

// syncRoutesNow is the periodic sync with the current time.
func (s *Server) syncRoutesNow(ctx context.Context) {
	s.syncRoutes(ctx, time.Now().UTC())
}

func routesEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// ---- node resolution and relay ----

// resolveNode returns how this replica can reach nodeID: a local direct or
// tunnel connection with parked capacity, a relay connection to a live
// replica that holds its tunnels, or (HA, direct mode) a connection built
// from the stored node row.
func (s *Server) resolveNode(ctx context.Context, nodeID string) (*nodeConn, error) {
	local, hasLocal := s.nodes.get(nodeID)
	if hasLocal && (local.pool == nil || len(local.pool) > 0) {
		return local, nil
	}
	if s.ha {
		// Another replica that has none parked either is no better.
		if nc := s.relayConnFor(ctx, nodeID, !hasLocal || !local.busy()); nc != nil {
			return nc, nil
		}
		if n, err := s.cfg.Store.GetNode(ctx, nodeID); err == nil && n.URL != "" {
			nc, derr := s.directConnFor(n)
			if derr == nil {
				return nc, nil
			}
			s.log.WarnContext(ctx, "ha: direct node token unavailable", "node", n.ID, "err", derr)
		}
		if hasLocal {
			return local, nil // tunnel pool temporarily empty: wait for a replacement
		}
		// A replica that drains gives a node up once another one has it, which may
		// be this one since the first look.
		if nc, ok := s.nodes.get(nodeID); ok {
			return nc, nil
		}
		return nil, &apiError{code: http.StatusServiceUnavailable, msg: "node " + nodeID + " is not connected"}
	}
	if hasLocal {
		return local, nil
	}
	if s.moved.Load() != nil {
		return s.newNodeConn(nodeID, "", ""), nil // the next process knows the way
	}
	return nil, &apiError{code: http.StatusServiceUnavailable, msg: "node " + nodeID + " is not connected"}
}

// nodeConnected reports whether a replica can reach nodeID (scheduler check).
func (s *Server) nodeConnected(ctx context.Context, nodeID string) bool {
	if _, ok := s.nodes.get(nodeID); ok {
		return true
	}
	if !s.ha {
		return false
	}
	if s.relayConnFor(ctx, nodeID, true) != nil {
		return true
	}
	if n, err := s.cfg.Store.GetNode(ctx, nodeID); err == nil && n.URL != "" {
		_, derr := s.nodeTokenFor(n)
		return derr == nil
	}
	return false
}

// relayConnFor picks a live replica holding tunnel connections for nodeID
// and returns a cached relay nodeConn to it. With busy, one where they are all in
// use will do if no other has any, and then one that drains.
func (s *Server) relayConnFor(ctx context.Context, nodeID string, busy bool) *nodeConn {
	return s.relayConn(ctx, nodeID, func(rt store.Replica) bool { return busy || !rt.Busy && !rt.Draining })
}

// relayConn is the way to nodeID through the first replica that will do. Those
// that drain come last.
func (s *Server) relayConn(ctx context.Context, nodeID string, will func(store.Replica) bool) *nodeConn {
	if s.routeStore == nil {
		return nil
	}
	now := time.Now().UTC()
	routes, err := s.routeStore.ListNodeRoutes(ctx, nodeID, s.replicaID, now.Add(-replicaTTL), now.Add(-routeTTL))
	if err != nil {
		if s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "ha: list node routes failed", "node", nodeID, "err", err)
		}
		return nil
	}
	for _, rt := range routes {
		if !will(rt) || !s.replicaReachable(ctx, rt) {
			continue
		}
		if nc := s.cachedRelayConn(nodeID, rt); nc != nil {
			return nc
		}
	}
	return nil
}

func unixDialable(path string) bool {
	c, err := net.DialTimeout("unix", path, 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// cachedRelayConn returns nil for a replica that has no usable address.
func (s *Server) cachedRelayConn(nodeID string, rt store.Replica) *nodeConn {
	peer, network, err := s.networkPeer(rt)
	if err != nil {
		return nil
	}
	key := "relay|" + rt.ID + "|" + nodeID + "|" + rt.InternalAddr
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	// One whose peer was dropped meanwhile (dropDeadPeers) is made again.
	if nc := s.relayConns[key]; nc != nil && nc.peer == peer {
		return nc
	}
	var nc *nodeConn
	if network {
		nc = newRelayNodeConn(nodeID, peer.transport, "")
		nc.peer = peer
	} else {
		nc = newRelayNodeConn(nodeID, unixTransport(rt.InternalAddr), s.clusterSecret)
	}
	nc.client.Transport.(*relayTransport).metrics = s.cfg.Metrics
	nc.log = s.log
	s.relayConns[key] = nc
	return nc
}

// nodeTokenFor decrypts the node token stored for a node (HA). The plaintext
// and the ciphertext are never logged.
func (s *Server) nodeTokenFor(n store.Node) (string, error) {
	if n.TokenEnc == "" {
		return "", errors.New("no encrypted node token stored")
	}
	return cluster.Decrypt(s.clusterSecret, n.TokenEnc)
}

// directConnFor builds (and caches) a direct-mode node connection in HA using
// the encrypted token stored with the node row, so any replica can call it.
func (s *Server) directConnFor(n store.Node) (*nodeConn, error) {
	tok, err := s.nodeTokenFor(n)
	if err != nil {
		return nil, err
	}
	key := "direct|" + n.ID + "|" + n.URL
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	if nc := s.relayConns[key]; nc != nil && nc.getToken() == tok {
		nc.learn(nodeFeatures(n)) // it may be another version now
		return nc, nil
	}
	if old := s.relayConns[key]; old != nil {
		old.close()
	}
	nc := s.newNodeConn(n.ID, tok, n.URL)
	nc.learn(nodeFeatures(n))
	s.relayConns[key] = nc
	return nc, nil
}

// relayNodeConn is a nodeConn whose HTTP transport dials another replica's
// relay and prefixes every request path with /relay/<node-id>. secret is only
// for a Unix socket: on the network the connection says who calls.
func newRelayNodeConn(nodeID string, base *http.Transport, secret string) *nodeConn {
	nc := &nodeConn{id: nodeID, base: "http://relay"}
	nc.learn(proto.NodeFeatures) // the other replica knows the node
	nc.client = &http.Client{CheckRedirect: noRedirect, Transport: &relayTransport{nodeID: nodeID, secret: secret, base: base}}
	return nc
}

// unixTransport dials another replica's relay socket.
func unixTransport(sockPath string) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     60 * time.Second,
	}
}

type relayTransport struct {
	nodeID  string
	secret  string
	base    *http.Transport
	metrics *metrics.Gateway
}

func (t *relayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Path = "/relay/" + t.nodeID + req.URL.Path
	out.URL.RawPath = ""
	out.Header.Del(headerClusterSecret) // whatever a client sent
	if t.secret != "" {
		out.Header.Set(headerClusterSecret, t.secret)
	}
	began := time.Now()
	resp, err := t.base.RoundTrip(out)
	if err == nil || req.Context().Err() == nil {
		t.metrics.RelayedOut(began, err)
	}
	return resp, err
}

func (t *relayTransport) CloseIdleConnections() { t.base.CloseIdleConnections() }

// fromReplica reports whether a request to the relay comes from a replica of
// this cluster: by its certificate on the network, where the secret would not
// be enough, and by the secret on the Unix socket.
func (s *Server) fromReplica(r *http.Request) bool {
	if s.relayNetwork {
		return r.TLS != nil && len(r.TLS.VerifiedChains) > 0
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(headerClusterSecret)), []byte(s.clusterSecret)) == 1
}

// relayHandler serves this replica's internal relay:
// /relay/{node-id}{internal-node-path}. It verifies who calls, then forwards the
// request to the local node connection through the node's tunnel (normal
// requests, SSE streams and Upgrade/WebSocket).
func (s *Server) relayHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.fromReplica(r) {
			s.writeErr(w, r, &apiError{code: http.StatusUnauthorized, msg: "bad cluster secret"})
			return
		}
		if r.URL.Path == relayPing {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, peerViewers); ok && r.Method == http.MethodPost {
			s.viewers.close(id)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/relay/")
		if !ok {
			s.writeErr(w, r, &apiError{code: http.StatusNotFound, msg: "not found"})
			return
		}
		i := strings.IndexByte(rest, '/')
		if i <= 0 {
			s.writeErr(w, r, &apiError{code: http.StatusNotFound, msg: "not found"})
			return
		}
		s.relayTo(w, r, rest[:i], rest[i:])
	})
}

// relayTo sends the call of another gateway process on to a node of this one.
func (s *Server) relayTo(w http.ResponseWriter, r *http.Request, nodeID, internalPath string) {
	nc, ok := s.nodes.get(nodeID)
	if !ok {
		s.writeErr(w, r, &apiError{code: http.StatusServiceUnavailable, msg: "node " + nodeID + " is not connected"})
		return
	}
	s.cfg.Metrics.RelayedIn()
	defer s.open.Begin(openset.Relay, r.Method != http.MethodGet && r.Method != http.MethodHead)()
	s.lastAnswer(w, r)
	target, err := url.Parse(nc.base)
	if err != nil {
		s.writeErr(w, r, nc.unreachable(err))
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &url.URL{Scheme: target.Scheme, Host: target.Host, Path: internalPath, RawQuery: pr.In.URL.RawQuery}
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-API-Key")
			pr.Out.Header.Del(headerClusterSecret)
			pr.Out.Header.Set(proto.HeaderNodeToken, nc.getToken())
			if !nc.keepsActor.Load() {
				pr.Out.Header.Del(proto.HeaderActor)
			}
			if !nc.keepsBy.Load() {
				pr.Out.Header.Del(proto.HeaderBy)
			}
			pr.SetXForwarded()
		},
		Transport:     nc.client.Transport,
		FlushInterval: -1,
		BufferPool:    &transport.Buffers,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.writeErr(w, r, nc.unreachable(err))
		},
	}
	transport.FullDuplex(w)
	if strings.HasSuffix(internalPath, "/guest/v1/pty") {
		w = transport.Unsent(w)
	}
	rp.ServeHTTP(w, r)
}

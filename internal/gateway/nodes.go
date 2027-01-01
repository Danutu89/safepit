package gateway

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/tcpalive"
)

// tunnelUpgrade must match node.TunnelUpgrade.
const tunnelUpgrade = "safepit-tunnel"

// heartbeatInterval is what nodes are told; a node is offline after 3 misses.
const heartbeatInterval = 10 * time.Second

// pendingPlainToken is the non-HA pending node token kept in memory only
// (HA keeps the pending token encrypted in store.Node.PendingTokenEnc).
type pendingPlainToken struct {
	token string
	hash  string
}

// nodeConn is how the gateway reaches one node.
type nodeConn struct {
	id      string
	tokenMu sync.RWMutex
	token   string
	// promoteMu is held from the write that makes the pending token the current
	// one in the node's row until token has it too: see promoteNode.
	promoteMu  sync.Mutex
	directURL  string // as the node gave it, "" = tunnel mode
	base       string // "http://10.0.0.5:7070" (direct) or "http://tunnel" (tunnel)
	client     *http.Client
	pool       chan net.Conn // tunnel mode only
	parkMu     sync.Mutex    // orders park against close
	closed     bool
	emptySince time.Time     // since when none is parked, as far as look knows; zero = one is
	cut        bool          // the last parked ones were ended by the other side
	had        bool          // one was parked at some time
	done       chan struct{} // closed by close; tunnel mode only
	waiting    atomic.Int32  // requests in take
	crowded    time.Time     // since when more than parkedKeep are parked; for trim
	peer       *relayPeer    // the replica it goes through, if on the network
	keepsActor atomic.Bool   // see proto.NodeFeatureStates
	keepsBy    atomic.Bool   // see proto.NodeFeatureAttribution
	// beatAt is when its last heartbeat arrived here (unix ns), which counts
	// from then on, also while the record of it still waits for the disk.
	beatAt atomic.Int64
	log    *slog.Logger // where failures to reach the node are told in full; nil = default
}

func (nc *nodeConn) getToken() string {
	nc.tokenMu.RLock()
	defer nc.tokenMu.RUnlock()
	return nc.token
}

func (nc *nodeConn) setToken(tok string) {
	nc.tokenMu.Lock()
	nc.token = tok
	nc.tokenMu.Unlock()
}

// registry holds live connections to nodes (tokens are in memory only: a
// gateway restart makes nodes re-register, which they do on their own).
type registry struct {
	mu    sync.Mutex
	nodes map[string]*nodeConn
}

func newRegistry() *registry { return &registry{nodes: map[string]*nodeConn{}} }

func (r *registry) get(id string) (*nodeConn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[id]
	return n, ok
}

func (r *registry) put(nc *nodeConn) {
	r.mu.Lock()
	old := r.nodes[nc.id]
	r.nodes[nc.id] = nc
	r.mu.Unlock()
	if old != nil {
		old.close()
	}
}

// getOrPut returns the node's live connection, or stores and returns nc.
func (r *registry) getOrPut(nc *nodeConn) *nodeConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.nodes[nc.id]; ok {
		return old
	}
	r.nodes[nc.id] = nc
	return nc
}

// all returns a snapshot of the current node connections.
func (r *registry) all() []*nodeConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*nodeConn, 0, len(r.nodes))
	for _, nc := range r.nodes {
		out = append(out, nc)
	}
	return out
}

// removeIfSame removes id only if it still points at nc.
func (r *registry) removeIfSame(id string, nc *nodeConn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodes[id] != nc {
		return false
	}
	delete(r.nodes, id)
	return true
}

func (r *registry) closeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range r.nodes {
		n.close()
	}
}

// errNodeUnreachable marks a call that got no answer from its node (502).
var errNodeUnreachable = errors.New("node unreachable")

// unreachableError is a call that got no answer from its node, or half of one.
// Clients see the message; the cause names internal addresses and is only
// logged. It stays in the chain for callers that need to know what happened.
type unreachableError struct{ cause error }

func (e *unreachableError) Error() string {
	if errors.Is(e.cause, errNoTunnel) {
		return "node is not connected"
	}
	return errNodeUnreachable.Error()
}
func (e *unreachableError) Is(target error) bool { return target == errNodeUnreachable }
func (e *unreachableError) Unwrap() error        { return e.cause }

// unreachable logs why a call to the node failed and returns the error to pass
// on. A client that went away is not worth a line.
func (nc *nodeConn) unreachable(cause error) error {
	if !errors.Is(cause, context.Canceled) {
		nc.logger().Warn("call to node failed", "node", nc.id, "base", nc.base, "err", cause)
	}
	return &unreachableError{cause}
}

func (nc *nodeConn) logger() *slog.Logger {
	if nc.log == nil {
		return slog.Default()
	}
	return nc.log
}

// answersTimeout bounds the question of answers.
const answersTimeout = 5 * time.Second

// answers asks the node for its info. An answer that broke off looks the same
// whether the sandbox or its node went away.
func (nc *nodeConn) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, answersTimeout)
	defer cancel()
	var info struct{}
	err := nc.do(ctx, http.MethodGet, "/internal/v1/info", nil, &info)
	var ae *apiError
	if errors.As(err, &ae) { // of the replica that relays to the node, or of the node
		return ae.code < 500
	}
	return err == nil
}

// errNoTunnel means a node has no open tunnel: nothing was sent to it.
var errNoTunnel = errors.New("gateway: no tunnel connection from node")

// errNodeRefused means the node does not know the gateway's token: it did
// nothing, and the caller's own key has no part in it.
var errNodeRefused = errors.New("gateway: the node refused the gateway's token")

// noRedirect makes the node HTTP clients return a redirect answer as it is.
// Whatever runs in a sandbox can answer a guest call with a redirect; following
// it would send the node token to any host, or to another sandbox of the node.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// directConnectTimeout bounds the TCP connection to a node called directly, and
// then its TLS handshake. The answer itself has no limit: an exec stream may
// stay silent for as long as its command runs.
var directConnectTimeout = 10 * time.Second

func (s *Server) newNodeConn(id, token, directURL string) *nodeConn {
	nc := newNodeConn(id, token, directURL)
	nc.log = s.log
	if t, ok := nc.client.Transport.(*http.Transport); ok {
		nc.client.Transport = &nodeTransport{Transport: t, s: s, nc: nc}
	}
	return nc
}

func newNodeConn(id, token, directURL string) *nodeConn {
	nc := &nodeConn{id: id, token: token, directURL: directURL}
	if directURL != "" {
		nc.base = strings.TrimRight(directURL, "/")
		nc.client = &http.Client{CheckRedirect: noRedirect, Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: directConnectTimeout}).DialContext,
			TLSHandshakeTimeout: directConnectTimeout,
			ForceAttemptHTTP2:   true, // still, with a dialer of our own
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     60 * time.Second,
		}}
		return nc
	}
	nc.base = "http://tunnel"
	nc.pool = make(chan net.Conn, 64)
	nc.done = make(chan struct{})
	nc.client = &http.Client{CheckRedirect: noRedirect, Transport: &http.Transport{
		Proxy:               nil,
		DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return nc.take(ctx) },
		MaxIdleConnsPerHost: 32, // as in direct mode: the next burst needs no new tunnels for these
		IdleConnTimeout:     30 * time.Second,
	}}
	return nc
}

// take hands out a parked tunnel connection, signalling the node with one
// byte so it opens a replacement, and tunnels for the requests that still wait.
// When none is parked it waits a little for the
// replacements, but not on a closed nodeConn, which gets no more tunnels.
func (nc *nodeConn) take(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	nc.look()
	nc.waiting.Add(1)
	defer nc.waiting.Add(-1)
	for {
		select {
		case <-nc.done:
			return nil, fmt.Errorf("%w %s: connection closed", errNoTunnel, nc.id)
		case c := <-nc.pool:
			c = nc.answering(c)
			if nc.isClosed() { // both were ready
				c.Close()
				continue
			}
			if _, err := c.Write([]byte{nc.missing()}); err != nil {
				c.Close()
				continue
			}
			return c, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("%w %s", errNoTunnel, nc.id)
		}
	}
}

// answering returns c, or another parked tunnel if the node doesn't answer on c
// and may have opened new ones since. Without a better one a silent tunnel is
// used all the same: if this is an outage, the request arrives after it.
func (nc *nodeConn) answering(c net.Conn) net.Conn {
	for range len(nc.pool) {
		if !tunnelSilent(c) {
			break
		}
		select {
		case next := <-nc.pool:
			if !nc.park(c) {
				c.Close()
			}
			c = next
		default:
			return c
		}
	}
	return c
}

// tunnelSilent is a variable for tests.
var tunnelSilent = tcpalive.Silent

// park adds a tunnel connection to the pool. It reports false when the pool
// is full or the nodeConn was closed meanwhile (the node registered again):
// nobody would take the connection, so the caller drops it and the node dials
// a new one.
func (nc *nodeConn) park(c net.Conn) bool {
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	if nc.closed {
		return false
	}
	select {
	case nc.pool <- c:
		nc.emptySince, nc.cut, nc.had = time.Time{}, false, true
		return true
	default:
		return false
	}
}

func (nc *nodeConn) isClosed() bool {
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	return nc.closed
}

// close drops the parked tunnels and wakes the requests waiting for one.
func (nc *nodeConn) close() {
	nc.parkMu.Lock()
	if !nc.closed && nc.done != nil {
		close(nc.done)
	}
	nc.closed = true
	nc.parkMu.Unlock()
	if t, ok := nc.client.Transport.(interface{ CloseIdleConnections() }); ok {
		t.CloseIdleConnections()
	}
	if nc.pool != nil {
		for {
			select {
			case c := <-nc.pool:
				c.Close()
			default:
				return
			}
		}
	}
}

// missing is how many tunnels the node should open for the one that is being
// taken: its replacement, and one for every other request that waits and finds
// none parked. Older nodes open one, whatever it says.
func (nc *nodeConn) missing() byte {
	return byte(min(max(int(nc.waiting.Load())-len(nc.pool), 1), math.MaxUint8))
}

// A burst can leave more tunnels parked than a node keeps idle: its requests
// gave up, or the tunnels came to another replica than the one that asked.
const (
	parkedKeep    = 8
	parkedKeepFor = 30 * time.Second
)

// trim closes what a burst left parked, the oldest first. Only the gateway can:
// the node can't know which of them is just being taken.
func (nc *nodeConn) trim(now time.Time) {
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	if len(nc.pool) <= parkedKeep {
		nc.crowded = time.Time{}
		return
	}
	if nc.crowded.IsZero() {
		nc.crowded = now
	}
	if now.Sub(nc.crowded) < parkedKeepFor {
		return
	}
	for len(nc.pool) > parkedKeep {
		select {
		case c := <-nc.pool:
			c.Close()
		default:
			return
		}
	}
}

// learn notes what the node can do that older ones can't: these headers would
// go on to the sandbox.
func (nc *nodeConn) learn(features []string) {
	nc.keepsActor.Store(slices.Contains(features, proto.NodeFeatureStates))
	nc.keepsBy.Store(slices.Contains(features, proto.NodeFeatureAttribution))
}

// headers are those of a request to the node on behalf of who is behind ctx.
func (nc *nodeConn) headers(ctx context.Context) http.Header {
	h := http.Header{proto.HeaderNodeToken: {nc.getToken()}}
	if a := actorIn(ctx); a != "" && nc.keepsActor.Load() {
		h.Set(proto.HeaderActor, a)
	}
	if by := byIn(ctx); by != (proto.ExecBy{}) && nc.keepsBy.Load() {
		h.Set(proto.HeaderBy, by.Header())
	}
	return h
}

// sign puts headers on req, whatever its client had there.
func (nc *nodeConn) sign(req *http.Request) {
	req.Header.Del(proto.HeaderActor)
	req.Header.Del(proto.HeaderBy)
	maps.Copy(req.Header, nc.headers(req.Context()))
}

// maxNodeAnswer bounds an answer that is read as a whole: the machine may be
// that of a customer. The longest ones list all the sandboxes of a node.
const maxNodeAnswer = 64 << 20

// do calls the node's internal API.
func (nc *nodeConn) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, nc.base+path, body)
	if err != nil {
		return nc.unreachable(err)
	}
	nc.sign(req)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := nc.client.Do(req)
	if err != nil {
		return nc.unreachable(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nc.unreachable(errNodeRefused)
	}
	if resp.StatusCode >= 300 {
		var pe proto.Error
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(b, &pe) != nil || pe.Error == "" {
			pe.Error = strings.TrimSpace(string(b))
		}
		if resp.StatusCode == http.StatusGone { // reads as lostError, which answers the next call
			return &apiError{code: http.StatusGone, msg: pe.Error}
		}
		if pe.Blocked {
			return blockedErr(proto.StartsBlocked{Code: pe.Code, Message: pe.Error, URL: pe.URL})
		}
		return &apiError{code: resp.StatusCode, kind: pe.Code, msg: "node: " + pe.Error}
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxNodeAnswer)).Decode(out); err != nil {
			return nc.unreachable(fmt.Errorf("%s %s: read answer: %w", method, path, err))
		}
		return nil
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxNodeAnswer))
	return nil
}

// ---- registration, heartbeat, tunnel ----

// tokenMatchesNode reports whether a node token presented by a node matches
// the node's stored current or pending token hash (constant time).
func tokenMatchesNode(token string, n store.Node) bool {
	if token == "" || n.State == "revoked" {
		return false
	}
	matched, _ := nodeTokenMatches(token, n)
	return matched
}

// nodeTokenMatches checks token against the node's current and pending hashes.
func nodeTokenMatches(token string, n store.Node) (matched, pending bool) {
	if token == "" {
		return false, false
	}
	h := store.HashKey(token)
	if n.TokenHash != "" && subtle.ConstantTimeCompare([]byte(h), []byte(n.TokenHash)) == 1 {
		return true, false
	}
	if n.PendingTokenHash != "" && subtle.ConstantTimeCompare([]byte(h), []byte(n.PendingTokenHash)) == 1 {
		return true, true
	}
	return false, false
}

// joinGrant is what a usable join token allows.
type joinGrant struct {
	owner string // whose nodes join with it, "" for those that are for everybody
	hash  string // of the row to count a use in, "" for the token of the flag
}

// joinGrantOf looks for the join token of the request: the static explicit
// token (--join-token / SAFEPIT_JOIN_TOKEN), or a row in join_tokens that is not
// expired/revoked and has a use left. No use is counted. It is nil when there is
// none.
func (s *Server) joinGrantOf(r *http.Request) (*joinGrant, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return nil, nil
	}
	if s.cfg.JoinToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.JoinToken)) == 1 {
		return &joinGrant{}, nil
	}
	js, ok := s.cfg.Store.(store.JoinTokenStore)
	if !ok {
		return nil, nil
	}
	t, err := js.GetJoinTokenByHash(r.Context(), store.HashJoinToken(tok))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.RevokedAt != nil || t.ExpiresAt != nil && !t.ExpiresAt.After(time.Now()) || t.MaxUses > 0 && t.Uses >= t.MaxUses {
		return nil, nil
	}
	return &joinGrant{owner: t.OwnerID, hash: t.TokenHash}, nil
}

// joinNode records n, which joins with g, and counts the use of its token. With
// an owner that is one step, so that a node over the limit costs no use.
func (s *Server) joinNode(ctx context.Context, g joinGrant, n store.Node) error {
	var err error
	if js, ok := s.cfg.Store.(store.JoinTokenStore); ok && g.hash != "" {
		if g.owner != "" {
			err = js.JoinOwnNode(ctx, g.hash, time.Now().UTC(), n)
		} else if _, err = js.ConsumeJoinToken(ctx, g.hash, time.Now().UTC()); err == nil {
			err = s.cfg.Store.UpsertNode(ctx, n)
		}
	} else {
		err = s.cfg.Store.UpsertNode(ctx, n)
	}
	switch {
	case errors.Is(err, store.ErrJoinTokenInvalid): // used up meanwhile
		return errJoinToken
	case errors.Is(err, store.ErrConflict):
		return errNodeTaken(n.ID)
	}
	return ownerErr(err)
}

var errJoinToken = &apiError{code: http.StatusUnauthorized, msg: "bad join token"}

// validNodeURL reports whether the gateway can dial a direct-mode node at u.
func validNodeURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "http" || p.Scheme == "https") && p.Host != ""
}

// validNodeID reports whether a node can work under id. The node puts it
// unescaped in the paths of its heartbeat and tunnel, a relay cuts it at the
// first "/", and "|" separates the fields of the connection keys.
func validNodeID(id string) bool {
	return id != "" && id != "." && id != ".." && len(id) <= 253 && utf8.ValidString(id) &&
		!strings.ContainsAny(id, "/?#%|") && !strings.ContainsFunc(id, unicode.IsControl)
}

// storableInt reports whether n fits the stores' 32-bit columns.
func storableInt(n int) bool { return n >= math.MinInt32 && n <= math.MaxInt32 }

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req proto.RegisterNodeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || req.ID == "" {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "id is required"})
		return
	}
	if req.URL != "" && !validNodeURL(req.URL) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "url must be http://host[:port] or https://host[:port]"})
		return
	}
	if !validNodeID(req.ID) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "id must be at most 253 bytes of text without / ? # % | or control characters"})
		return
	}
	if !storableText(req.URL, req.Runtime, req.Version, req.CPUTemplate) || !storableInt(req.Capacity) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "a field has a NUL or a number over 32 bits"})
		return
	}
	if err := req.Labels.Check(); err != nil {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: err.Error()})
		return
	}
	existing, err := s.cfg.Store.GetNode(r.Context(), req.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, r, err)
		return
	}
	// An already registered node may re-register with its own current node
	// token alone (X-Safepit-Node-Token, hash compared in constant time) for that
	// same node id, online or stale, so an expired join token never locks it
	// out. Otherwise a valid join token is required.
	nodeTokenOK := exists && tokenMatchesNode(r.Header.Get(proto.HeaderNodeToken), existing)
	// Re-registering an existing, online node (fresh heartbeat within the
	// heartbeat TTL) needs its current node token, so holding only the join
	// token cannot hijack a live node's identity. A stale/offline/revoked
	// node may re-register with just the join token and gets a new random token.
	// The refusal must not count a use of the join token: a node retrying
	// until its old heartbeat expires would burn a max_uses token.
	conflict := exists && existing.State != "revoked" && time.Since(existing.LastHeartbeat) <= NodeTTL && !nodeTokenOK
	owner := existing.OwnerID // it stays
	var grant *joinGrant
	if !nodeTokenOK {
		if grant, err = s.joinGrantOf(r); err == nil && grant == nil {
			tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			err = s.notHere(tok, "join token", errJoinToken)
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if exists && grant.owner != existing.OwnerID {
			// Also of one that is gone: what is recorded on it would come here.
			s.writeErr(w, r, errNodeTaken(req.ID))
			return
		}
		owner = grant.owner
	}
	if owner != "" && req.URL != "" {
		// The gateway would call whatever is there, also in its own network.
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "a node of an owner connects by a tunnel: join without a url"})
		return
	}
	if owner != "" && len(req.Labels) > 0 {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: errOwnLabels.Error() + ": join without --label"})
		return
	}
	if conflict {
		s.writeErr(w, r, &apiError{code: http.StatusConflict, msg: "node " + req.ID + " is already registered and online; re-register with its current node token"})
		return
	}
	now := time.Now().UTC()
	tok := randomToken("spn_")
	n := store.Node{
		ID:              req.ID,
		OwnerID:         owner,
		URL:             req.URL,
		Runtime:         req.Runtime,
		Capacity:        req.Capacity,
		TokenHash:       store.HashKey(tok),
		Token:           tok,
		State:           "ready",
		Version:         req.Version,
		CPUTemplate:     req.CPUTemplate,
		SnapshotsShared: req.SnapshotsShared && owner == "",
		Features:        storedFeatures(req.Features),
		Resources:       storedResources(req.Resources),
		Built:           storedBuilt(req.Built),
		Labels:          req.Labels,
		LastHeartbeat:   now,
		TokenIssuedAt:   now,
	}
	if req.Closed {
		n.State = proto.NodeClosed
	}
	if existing.CreatedAt.IsZero() {
		n.CreatedAt = now
	}
	if s.ha {
		enc, err := cluster.Encrypt(s.clusterSecret, tok)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		n.TokenEnc = enc
	}
	if nodeTokenOK {
		// Only as long as that token is still the node's: a revoke that came
		// meanwhile must not be undone.
		wrote, err := s.upsertNodeIfNotRevoked(r.Context(), n, existing)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if !wrote {
			s.writeErr(w, r, errNodeBusy)
			return
		}
	} else if err := s.joinNode(r.Context(), *grant, n); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.forgetPendingPlain(req.ID)
	nc := s.newNodeConn(req.ID, tok, req.URL)
	nc.learn(req.Features)
	s.nodes.put(nc)
	s.nodeReported(req.ID, req.SandboxIDs, slices.Contains(req.Features, proto.NodeFeatureStates), nil, nil)
	labels := existing.Labels // which the row keeps
	if labels == nil {
		labels = req.Labels
	}
	s.log.Info("node registered", "node", req.ID, "owner", owner, "runtime", req.Runtime, "mode", map[bool]string{true: "tunnel", false: "direct"}[req.URL == ""])
	if TooOld(n) {
		s.log.Warn("the version of this node is too old: it gets no new sandboxes, and those it has go on", "node", n.ID, "owner", owner, "version", n.Version, "built", n.Built)
	}
	writeJSON(w, http.StatusOK, proto.RegisterNodeResponse{
		NodeToken:           tok,
		HeartbeatIntervalS:  int((s.heartbeatInterval + time.Second - 1) / time.Second),
		HeartbeatIntervalMs: int(s.heartbeatInterval / time.Millisecond),
		Labels:              labels,
	})
}

// errNodeAuth is nodeAuth's answer to an unknown node or a wrong token.
var errNodeAuth = errors.New("bad node token")

// nodeAuth checks the node token of a node calling the gateway: the current
// token or the pending rotation token (both hashes compared constant time).
// It returns the node row, the presented token and whether it matched the
// pending token. In HA a valid token hash is accepted even when this replica
// has no in-memory nodeConn yet.
func (s *Server) nodeAuth(r *http.Request) (n store.Node, tok string, pending bool, err error) {
	n, err = s.cfg.Store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return n, "", false, s.storeErr(err)
	}
	if err != nil || n.State == "revoked" || n.TokenHash == "" {
		return n, "", false, errNodeAuth
	}
	tok, _ = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	matched, pending := nodeTokenMatches(tok, n)
	if !matched {
		return n, "", false, errNodeAuth
	}
	if _, ok := s.nodes.get(n.ID); ok {
		return n, tok, pending, nil
	}
	if s.ha {
		return n, tok, pending, nil
	}
	return n, "", false, errNodeAuth // registered before a gateway restart: re-register
}

// promoteNodeToken makes the pending token the current one and clears the
// pending slot.
func promoteNodeToken(n *store.Node, now time.Time) {
	if n.PendingTokenHash == "" {
		return
	}
	n.TokenHash = n.PendingTokenHash
	n.TokenEnc = n.PendingTokenEnc
	if !n.PendingTokenIssuedAt.IsZero() {
		n.TokenIssuedAt = n.PendingTokenIssuedAt
	} else {
		n.TokenIssuedAt = now
	}
	n.PendingTokenHash = ""
	n.PendingTokenEnc = ""
	n.PendingTokenIssuedAt = time.Time{}
}

func (s *Server) issueNodeToken() (tok, enc string, err error) {
	tok = randomToken("spn_")
	if s.ha {
		enc, err = cluster.Encrypt(s.clusterSecret, tok)
		if err != nil {
			return "", "", err
		}
	}
	return tok, enc, nil
}

func (s *Server) rememberPendingPlain(nodeID, tok string) {
	if s.ha {
		return
	}
	s.pendingMu.Lock()
	s.pendingPlain[nodeID] = pendingPlainToken{token: tok, hash: store.HashKey(tok)}
	s.pendingMu.Unlock()
}

func (s *Server) forgetPendingPlain(nodeID string) {
	s.pendingMu.Lock()
	delete(s.pendingPlain, nodeID)
	s.pendingMu.Unlock()
}

// pendingTokenPlaintext returns the plaintext of the node's pending token:
// decrypted from the store row in HA, from the in-memory map otherwise.
func (s *Server) pendingTokenPlaintext(n store.Node) string {
	if s.ha {
		if n.PendingTokenEnc == "" {
			return ""
		}
		tok, err := cluster.Decrypt(s.clusterSecret, n.PendingTokenEnc)
		if err != nil {
			return ""
		}
		return tok
	}
	s.pendingMu.Lock()
	p := s.pendingPlain[n.ID]
	s.pendingMu.Unlock()
	if p.hash != n.PendingTokenHash {
		return ""
	}
	return p.token
}

func (s *Server) shouldRotateNodeToken(n store.Node, now time.Time) bool {
	if n.TokenRotate {
		return true
	}
	if s.nodeTokenTTL <= 0 {
		return false
	}
	if n.TokenIssuedAt.IsZero() {
		return true
	}
	return now.Sub(n.TokenIssuedAt) >= s.nodeTokenTTL
}

// upsertNodeIfNotRevoked writes n, changed from the row read, unless the node
// was revoked or its tokens changed after that read: writing it then would
// bring a replaced token back.
func (s *Server) upsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error) {
	if hs, ok := s.cfg.Store.(store.NodeHeartbeatStore); ok {
		return hs.UpsertNodeIfNotRevoked(ctx, n, read)
	}
	if err := s.cfg.Store.UpsertNode(ctx, n); err != nil {
		return false, err
	}
	return true, nil
}

// promoteNode writes n, whose pending token tok was just made the current one,
// as upsertNodeIfNotRevoked does, and gives tok to the node's connection.
// Between the two the row and the connection disagree, which is also how a
// connection that is no longer the node's looks: syncNodes waits for the end.
func (s *Server) promoteNode(ctx context.Context, n, read store.Node, tok string) (bool, error) {
	nc, ok := s.nodes.get(n.ID)
	if ok {
		nc.promoteMu.Lock()
		defer nc.promoteMu.Unlock()
	}
	wrote, err := s.upsertNodeIfNotRevoked(ctx, n, read)
	if err != nil || !wrote {
		return false, err
	}
	if !ok {
		nc, ok = s.nodes.get(n.ID) // it may have appeared meanwhile
	}
	if ok {
		nc.setToken(tok)
	}
	s.forgetPendingPlain(n.ID)
	return true, nil
}

// connReplaced reports whether nc no longer holds a token of its node, by the
// node's row as it is now, which it returns.
func (s *Server) connReplaced(ctx context.Context, nc *nodeConn) (store.Node, bool) {
	if !nc.promoteMu.TryLock() {
		return store.Node{}, false // being promoted: the next sync sees the result
	}
	defer nc.promoteMu.Unlock()
	row, err := s.cfg.Store.GetNode(ctx, nc.id)
	if err != nil {
		return row, errors.Is(err, store.ErrNotFound)
	}
	return row, !tokenMatchesNode(nc.getToken(), row)
}

func (s *Server) clearNodeTokenRotate(ctx context.Context, id string) {
	if ns, ok := s.cfg.Store.(store.NodeTokenStore); ok {
		_ = ns.ClearNodeTokenRotation(ctx, id)
	}
}

// nodeWriteTries is how many times a node's request reads the node's row
// again after its tokens changed before the write.
const nodeWriteTries = 3

var errNodeBusy = &apiError{code: http.StatusServiceUnavailable, msg: "the node's token is changing, try again"}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	auth := func() (n store.Node, presented string, usedPending, ok bool) {
		n, presented, usedPending, err := s.nodeAuth(r)
		if errors.Is(err, errNodeAuth) {
			err = &apiError{code: http.StatusNotFound, msg: "unknown node, register again"}
		}
		if err != nil {
			s.writeErr(w, r, err)
		}
		return n, presented, usedPending, err == nil
	}
	n, presented, usedPending, ok := auth()
	if !ok {
		return
	}
	if nc, ok := s.nodes.get(n.ID); ok {
		nc.beatAt.Store(time.Now().UnixNano())
	}
	var hb proto.HeartbeatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&hb); err != nil {
		hb.SandboxIDs, hb.Usage, hb.States, hb.Moves = nil, nil, nil, nil // maybe cut short: it proves nothing
	}
	if !storableText(hb.CPUTemplate) || !storableInt(hb.Sandboxes) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "a field has a NUL or a number over 32 bits"})
		return
	}
	for range nodeWriteTries {
		newToken, wrote, err := s.recordHeartbeat(r.Context(), n, presented, usedPending, hb)
		switch {
		case err != nil:
			s.writeErr(w, r, err)
			return
		case wrote:
			if ans := (proto.HeartbeatResponse{NodeToken: newToken, UsageTaken: s.takeUsage(r.Context(), n, hb.Usage), SleepAll: s.nodeSleeps(r.Context(), n, hb)}); ans != (proto.HeartbeatResponse{}) {
				writeJSON(w, http.StatusOK, ans)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// The row changed since it was read: is the token still good?
		if n, presented, usedPending, ok = auth(); !ok {
			return
		}
	}
	s.writeErr(w, r, errNodeBusy)
}

// recordHeartbeat writes hb in the node's row n as nodeAuth read it, and
// returns the token to rotate to, if any. Without wrote, the row changed
// meanwhile and nothing was done.
func (s *Server) recordHeartbeat(ctx context.Context, n store.Node, presented string, usedPending bool, hb proto.HeartbeatRequest) (newToken string, wrote bool, err error) {
	read, now := n, time.Now().UTC()
	if usedPending {
		promoteNodeToken(&n, now)
	}
	n.LastHeartbeat = now
	n.Sandboxes = hb.Sandboxes
	n.State = "ready"
	if hb.Closed {
		n.State = proto.NodeClosed
	}
	if hb.Draining {
		n.State = proto.NodeDraining // until it registers again
	}
	n.CPUTemplate = hb.CPUTemplate
	n.SnapshotsShared = hb.SnapshotsShared && n.OwnerID == ""
	n.Features, n.Resources, n.Built = storedFeatures(hb.Features), storedResources(hb.Resources), storedBuilt(hb.Built)

	issuedPending := false
	if n.PendingTokenHash != "" {
		// Resend the same pending token after a lost response or a crash on
		// the node side before it persisted/used it.
		if tok := s.pendingTokenPlaintext(n); tok != "" && store.HashKey(tok) == n.PendingTokenHash {
			newToken = tok
		} else {
			tok, enc, err := s.issueNodeToken()
			if err != nil {
				return "", false, err
			}
			n.PendingTokenHash = store.HashKey(tok)
			n.PendingTokenEnc = enc
			n.PendingTokenIssuedAt = now
			newToken = tok
			issuedPending = true
		}
	} else if s.shouldRotateNodeToken(n, now) {
		tok, enc, err := s.issueNodeToken()
		if err != nil {
			return "", false, err
		}
		n.PendingTokenHash = store.HashKey(tok)
		n.PendingTokenEnc = enc
		n.PendingTokenIssuedAt = now
		n.TokenRotate = false
		newToken = tok
		issuedPending = true
	}
	if usedPending {
		wrote, err = s.promoteNode(ctx, n, read, presented)
	} else {
		wrote, err = s.upsertNodeIfNotRevoked(ctx, n, read)
	}
	if err != nil || !wrote {
		return "", false, err
	}
	if issuedPending {
		s.rememberPendingPlain(n.ID, newToken)
		s.clearNodeTokenRotate(ctx, n.ID)
	}
	tells := slices.Contains(hb.Features, proto.NodeFeatureStates)
	if nc, ok := s.nodes.get(n.ID); ok {
		nc.learn(hb.Features)
	}
	s.nodeReported(n.ID, hb.SandboxIDs, tells, hb.States, hb.Moves)
	if n.OwnerID == "" { // the others are in none
		s.settleMoves(n.ID, hb.Moves)
	}
	s.noteStored(ctx, n.ID, hb.Stored)
	return newToken, true, nil
}

// storedNote is what a node last said that its hibernated sandboxes take.
type storedNote struct {
	bytes map[string]int64
	at    time.Time
}

// storedAgain is how old a note may be before the store is compared with it
// again: with several replicas another one may have heard something else since.
const storedAgain = time.Minute

// noteStored records what the hibernated sandboxes of a node take, when that
// changed.
func (s *Server) noteStored(ctx context.Context, nodeID string, bytes map[string]int64) {
	if bytes == nil {
		return // an older node
	}
	now := time.Now()
	s.storedMu.Lock()
	last, ok := s.stored[nodeID]
	s.storedMu.Unlock()
	if ok && now.Sub(last.at) < storedAgain && maps.Equal(last.bytes, bytes) {
		return
	}
	bytes = maps.Clone(bytes)
	maps.DeleteFunc(bytes, func(_ string, n int64) bool { return n < 0 || n > maxStoredBytes })
	if err := s.cfg.Store.SetStoredBytes(ctx, nodeID, bytes); err != nil {
		s.log.WarnContext(ctx, "what the hibernated sandboxes of a node take is not recorded", "node", nodeID, "err", err)
		return
	}
	s.storedMu.Lock()
	defer s.storedMu.Unlock()
	s.stored[nodeID] = storedNote{bytes: bytes, at: now}
}

func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	auth := func() (n store.Node, tok string, usedPending, ok bool) {
		n, tok, usedPending, err := s.nodeAuth(r)
		if errors.Is(err, errNodeAuth) {
			err = &apiError{code: http.StatusUnauthorized, msg: "bad node token"}
		}
		if err != nil {
			s.writeErr(w, r, err)
		}
		return n, tok, usedPending, err == nil
	}
	n, tok, usedPending, ok := auth()
	if !ok {
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), tunnelUpgrade) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "expected Upgrade: " + tunnelUpgrade})
		return
	}
	// A node dials its tunnels together: one of them promotes the token, the
	// others then find it the current one.
	for try := 0; usedPending; try++ {
		if try == nodeWriteTries {
			s.writeErr(w, r, errNodeBusy)
			return
		}
		read := n
		promoteNodeToken(&n, time.Now().UTC())
		wrote, err := s.promoteNode(r.Context(), n, read, tok)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if wrote {
			break
		}
		if n, tok, usedPending, ok = auth(); !ok {
			return
		}
	}
	if s.refusesTunnel(n.ID) {
		s.writeErr(w, r, errStopping)
		return
	}
	nc, ok := s.nodes.get(n.ID)
	if !ok {
		// HA: the node registered through another replica (or before this
		// replica saw it). Build the tunnel connection from the stored row.
		if !s.ha || n.URL != "" {
			s.writeErr(w, r, &apiError{code: http.StatusConflict, msg: "node registered in direct mode"})
			return
		}
		// The node opens its tunnels at the same time: they must share a pool.
		nc = s.newNodeConn(n.ID, tok, "")
		nc.learn(nodeFeatures(n))
		nc = s.nodes.getOrPut(nc)
	}
	if nc.pool == nil {
		s.writeErr(w, r, &apiError{code: http.StatusConflict, msg: "node registered in direct mode"})
		return
	}
	counted := func(c net.Conn) net.Conn { return c }
	if n.OwnerID != "" {
		o, err := s.traffic.join(r.Context(), n.OwnerID)
		if err != nil {
			s.writeErr(w, r, s.storeErr(err))
			return
		}
		defer s.traffic.leave(o)
		counted = o.paid
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		s.writeErr(w, r, &apiError{code: http.StatusInternalServerError, msg: "hijack unsupported"})
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + tunnelUpgrade + "\r\n\r\n")
	if err := buf.Flush(); err != nil {
		conn.Close()
		return
	}
	tcpalive.Watch(conn)
	var c net.Conn = conn
	if buf.Reader.Buffered() > 0 {
		c = &bufConn{Conn: conn, r: buf.Reader}
	}
	if c = counted(c); !nc.park(c) {
		c.Close()
		return
	}
	if s.ha {
		s.noteTunnel(n.ID)
	}
}

// syncNodes periodically reconciles in-memory node connections with the
// store: revoked/missing nodes have their tunnels and cached connections
// dropped on every replica, and promoted/re-registered tokens are updated in
// HA (decrypted with the cluster secret).
func (s *Server) nodeSyncLoop() {
	interval := time.Second
	if hb := s.heartbeatInterval; hb > 0 && hb/2 < interval {
		interval = hb / 2
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.baseCtx.Done():
			return
		case <-s.movedOn:
			return // the tokens change without this process now
		case <-t.C:
			s.syncNodes()
		}
	}
}

func (s *Server) syncNodes() {
	ctx, cancel := context.WithTimeout(s.baseCtx, 3*time.Second)
	defer cancel()
	// Connections first, rows second: a node writes its row before its
	// connection appears, so one that registers in between is left alone
	// instead of being compared with rows read before it registered.
	conns := s.nodes.all()
	for _, nc := range conns {
		nc.trim(time.Now())
	}
	rows, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return
	}
	byID := make(map[string]store.Node, len(rows))
	for _, n := range rows {
		byID[n.ID] = n
	}
	changedRoutes := false
	for _, nc := range conns {
		if s.replaced.Load() && !s.ha {
			return // the rows are the next process's
		}
		if nc.look() {
			changedRoutes = true // the other replicas should not wait here for it
		}
		row, ok := byID[nc.id]
		if !ok || row.State == "revoked" || row.TokenHash == "" {
			if s.nodes.removeIfSame(nc.id, nc) {
				nc.close()
				s.dropRelayConnsForNode(nc.id)
				s.forgetPendingPlain(nc.id)
				changedRoutes = true
			}
			continue
		}
		if tokenMatchesNode(nc.getToken(), row) {
			continue
		}
		// The rows were read earlier: the token may have rotated since.
		if row, ok = s.connReplaced(ctx, nc); !ok {
			continue
		}
		if s.ha && row.TokenEnc != "" {
			if newTok, derr := cluster.Decrypt(s.clusterSecret, row.TokenEnc); derr == nil {
				nc.setToken(newTok)
				// It registered through another replica, maybe as a new process:
				// the tunnels that are parked here may lead to the one before.
				nc.dropParked()
				s.dropRelayConnsForNode(nc.id)
				continue
			}
		}
		if s.nodes.removeIfSame(nc.id, nc) {
			nc.close()
			s.dropRelayConnsForNode(nc.id)
			changedRoutes = true
		}
	}
	for _, row := range rows {
		if row.State == "revoked" {
			s.dropRelayConnsForNode(row.ID)
		}
	}
	if changedRoutes && s.ha {
		s.syncRoutesNow(ctx)
	}
}

// dropRelayConnsForNode closes cached relay/direct connections that belong to
// nodeID (keys are "direct|node|url" or "relay|replica|node|addr").
func (s *Server) dropRelayConnsForNode(nodeID string) {
	needle := "|" + nodeID + "|"
	s.relayMu.Lock()
	defer s.relayMu.Unlock()
	for k, nc := range s.relayConns {
		if strings.Contains(k, needle) {
			nc.close()
			delete(s.relayConns, k)
		}
	}
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// NetConn is for tcpalive.
func (c *bufConn) NetConn() net.Conn { return c.Conn }

func bearerEquals(r *http.Request, want string) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(tok), []byte(want)) == 1
}

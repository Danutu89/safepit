package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/tcpalive"
	"github.com/Danutu89/safepit/internal/version"
)

// TunnelUpgrade is the Upgrade token of the outbound tunnel.
const TunnelUpgrade = "safepit-tunnel"

// JoinConfig configures `sp join`.
type JoinConfig struct {
	GatewayURL string // https://safepit.example.com
	JoinToken  string
	// AdvertiseURL, when set, registers the node in direct mode (the
	// gateway dials it, e.g. a k3s DaemonSet pod). Empty = tunnel mode: the
	// node opens outbound connections and the gateway sends requests over
	// them, so the worker needs no open port.
	AdvertiseURL string
	// IdleTunnels is how many parked connections the node keeps (default 4).
	IdleTunnels int
	HTTPClient  *http.Client
	TLSConfig   *tls.Config
	// Dial, when set, opens every connection to the gateway instead of
	// dialing GatewayURL, which must then be http (the in-process node of
	// role all).
	Dial func(ctx context.Context) (net.Conn, error)

	// KeepTrying lets the first registration fail: the node has a token and
	// sandboxes, and nobody else would take its place.
	KeepTrying bool

	handshake time.Duration // for the gateway to answer a tunnel (0 = tunnelHandshake)
}

// tunnelHandshake is how long the gateway has to answer an opened tunnel.
const tunnelHandshake = 15 * time.Second

// Register registers the node once and installs the node token.
func (n *Node) Register(ctx context.Context, jc JoinConfig) (proto.RegisterNodeResponse, error) {
	req := proto.RegisterNodeRequest{
		ID:              n.cfg.ID,
		URL:             jc.AdvertiseURL,
		Runtime:         n.cfg.Runtime.Name(),
		Capacity:        n.cfg.Capacity,
		Version:         version.Version,
		CPUTemplate:     n.cpuTemplate(),
		SnapshotsShared: n.snapshotsShared(),
		SandboxIDs:      n.held(),
		Features:        proto.NodeFeatures,
		Resources:       n.resources(),
		Built:           built(),
		Closed:          n.entry().Closed,
		Labels:          n.cfg.Labels,
	}
	var resp proto.RegisterNodeResponse
	// Send the current node token when there is one (re-registration sends
	// it as X-Safepit-Node-Token so an online node cannot be hijacked with just
	// the join token; first registration sends no header).
	current, _ := n.token.Load().(string)
	if err := postJSONHeader(ctx, jc.client(), jc.GatewayURL+"/internal/v1/nodes/register", jc.JoinToken, current, req, &resp); err != nil {
		return resp, fmt.Errorf("register: %w", err)
	}
	if resp.NodeToken == "" {
		return resp, errors.New("register: gateway returned an empty node token")
	}
	previous := ""
	if cur := n.currentToken(); cur != "" && cur != resp.NodeToken {
		previous = cur
	}
	if n.cfg.TokenPath != "" {
		if err := saveNodeTokens(n.cfg.TokenPath, jc.GatewayURL, n.cfg.ID, resp.NodeToken, previous); err != nil {
			return resp, fmt.Errorf("register: persist node token: %w", err)
		}
	}
	n.installTokens(resp.NodeToken, previous)
	n.compareLabels(resp.Labels)
	n.rejoin.done()
	n.tellAllAgain()
	return resp, nil
}

// compareLabels warns when the gateway doesn't have the labels that this node was
// started with: an owner may then use it who should not, or can't who should.
func (n *Node) compareLabels(at proto.NodeLabels) {
	switch {
	case len(n.cfg.Labels) == 0 || maps.Equal(n.cfg.Labels, at):
	case len(at) == 0:
		n.log.Warn("the gateway has no labels for this node: they were taken away with sp node label, or it is of a version without them", "here", n.cfg.Labels.String())
	default:
		n.log.Warn("the gateway has other labels for this node, and those count: change them with sp node label", "here", n.cfg.Labels.String(), "gateway", at.String())
	}
}

// isLoopbackHost reports whether host is a loopback name or address.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// warnInsecureJoin logs one warning when a node joins a non-loopback gateway
// over plain http: both the join token and the node token travel in clear.
func warnInsecureJoin(log *slog.Logger, gatewayURL string) {
	u, err := url.Parse(gatewayURL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return
	}
	if isLoopbackHost(u.Hostname()) {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	log.Warn("joining a non-loopback gateway over plain http: join and node tokens travel in clear; use https", "gateway", gatewayURL)
}

func (jc JoinConfig) client() *http.Client {
	if jc.HTTPClient != nil {
		return jc.HTTPClient
	}
	if jc.Dial != nil {
		return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true, // the client lives for one request
			DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return jc.Dial(ctx) },
		}}
	}
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, // as above; and the next request may reach another replica
		TLSClientConfig:   jc.TLSConfig,
	}}
}

// Join registers the node, then keeps heartbeats and (in tunnel mode) the
// tunnel pool alive until ctx is done. It returns after the first
// successful registration has been done and tunnels are being opened;
// errors after that are retried in the background.
func (n *Node) Join(ctx context.Context, jc JoinConfig) error {
	if jc.Dial == nil {
		warnInsecureJoin(n.log, jc.GatewayURL)
	}
	if n.cfg.TokenPath != "" && n.currentToken() == "" {
		removeTokenLeftovers(n.cfg.TokenPath)
		f, err := loadNodeTokenFile(n.cfg.TokenPath, jc.GatewayURL, n.cfg.ID)
		if err != nil {
			n.log.WarnContext(ctx, "node token file ignored", "err", err)
		} else if f.Token != "" {
			n.installTokens(f.Token, f.Previous)
		}
	}
	n.dialing, n.stopDials = context.WithCancel(ctx)
	n.keys.link.Store(&jc)
	resp, err := n.Register(ctx, jc)
	switch {
	case err == nil:
		n.joined(jc, resp)
	case jc.KeepTrying:
		n.log.WarnContext(ctx, "the gateway can't be reached now", "err", err)
		go n.keepRegistering(jc)
	default:
		n.stopDials()
		return err
	}
	go n.sleepLoop(n.dialing)
	if jc.AdvertiseURL == "" {
		idle := jc.IdleTunnels
		if idle <= 0 {
			idle = 4
		}
		go n.tunnelPool(ctx, jc, idle)
	}
	return nil
}

func (n *Node) keepRegistering(jc JoinConfig) {
	for backoff := reconnectBackoffInitial; sleepCtx(n.dialing, backoff); backoff = nextBackoff(backoff, reconnectBackoffMax) {
		if resp, err := n.Register(n.dialing, jc); err == nil {
			n.joined(jc, resp)
			return
		}
	}
}

// joined starts the heartbeats, once the node is registered.
func (n *Node) joined(jc JoinConfig, resp proto.RegisterNodeResponse) {
	interval := time.Duration(resp.HeartbeatIntervalS) * time.Second
	if resp.HeartbeatIntervalMs > 0 {
		interval = time.Duration(resp.HeartbeatIntervalMs) * time.Millisecond
	}
	if interval <= 0 {
		interval = 10 * time.Second
	}
	go n.heartbeatLoop(n.dialing, jc, interval)
	go n.eventLoop(n.dialing, jc)
}

// Reconnect backoff: start fast (≤500 ms), double up to a bound.
const (
	reconnectBackoffInitial = 150 * time.Millisecond
	reconnectBackoffMax     = 2 * time.Second
)

func nextBackoff(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		return max
	}
	return d
}

func backoffFor(failures int32) time.Duration {
	d := reconnectBackoffInitial
	for i := int32(1); i < failures && d < reconnectBackoffMax; i++ {
		d *= 2
	}
	if d > reconnectBackoffMax {
		d = reconnectBackoffMax
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// heartbeatLoop sends heartbeats every `every`; after a failure (or a
// re-register) it retries with a bounded backoff starting at 150 ms so a
// node finds the remaining gateway replica quickly.
// heartbeatOnce sends one heartbeat with the current token; if the gateway
// rejects it (401/404) and a previous token is known, it retries with the
// previous one and reverts outgoing calls to it when accepted. A new token in
// the response is persisted before it is used; a persist failure keeps the
// old token (the gateway resends the pending token on the next heartbeat).
func (n *Node) heartbeatOnce(ctx context.Context, jc JoinConfig) (proto.HeartbeatResponse, error) {
	n.beat.Lock() // none while the node hands over, and none after
	defer n.beat.Unlock()
	if err := ctx.Err(); err != nil {
		return proto.HeartbeatResponse{}, err
	}
	usage, err := n.usageForBeat(ctx)
	if err != nil {
		return proto.HeartbeatResponse{}, err
	}
	cur := n.currentToken()
	resp, err := n.heartbeatWithToken(ctx, jc, cur, usage)
	if err != nil {
		if isAuthStatus(err) {
			if prev := n.previousToken(); prev != "" && prev != cur {
				if resp2, err2 := n.heartbeatWithToken(ctx, jc, prev, usage); err2 == nil {
					n.revertToPrevious(prev)
					if n.cfg.TokenPath != "" {
						if perr := saveNodeTokens(n.cfg.TokenPath, jc.GatewayURL, n.cfg.ID, prev, ""); perr != nil {
							n.log.WarnContext(ctx, "persist node token after fallback failed", "err", perr)
						}
					}
					resp, err = resp2, nil
					cur = prev
				}
			}
		}
	}
	if err != nil {
		return proto.HeartbeatResponse{}, err
	}
	if resp.UsageTaken || usage == nil {
		n.meter.taken(usage)
	}
	n.sleepAsked(ctx, resp.SleepAll)
	if resp.NodeToken != "" && resp.NodeToken != cur {
		if old := cur; old != "" {
			if n.cfg.TokenPath != "" {
				if perr := saveNodeTokens(n.cfg.TokenPath, jc.GatewayURL, n.cfg.ID, resp.NodeToken, old); perr != nil {
					return proto.HeartbeatResponse{}, fmt.Errorf("persist rotated node token: %w", perr)
				}
			}
			n.rotateToken(resp.NodeToken)
		} else {
			if n.cfg.TokenPath != "" {
				if perr := saveNodeTokens(n.cfg.TokenPath, jc.GatewayURL, n.cfg.ID, resp.NodeToken, ""); perr != nil {
					return proto.HeartbeatResponse{}, fmt.Errorf("persist rotated node token: %w", perr)
				}
			}
			n.rotateToken(resp.NodeToken)
		}
		n.log.InfoContext(ctx, "node token rotated")
	}
	return resp, nil
}

// usageForBeat is the count for a heartbeat, once it is on the disk. The
// heartbeat says that the node lives, which must not wait for the disk: when
// the save takes longer than usageSaveWait, it goes without the count, and a
// later one carries it.
func (n *Node) usageForBeat(ctx context.Context) (*proto.NodeUsage, error) {
	select {
	case <-n.meter.saveSoon(n.meterAll):
		return n.meter.news(), nil
	case <-time.After(usageSaveWait):
		n.log.Warn("the count of what sandboxes used is not on the disk yet: this heartbeat goes without it", "waited", usageSaveWait)
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (n *Node) heartbeatWithToken(ctx context.Context, jc JoinConfig, tok string, usage *proto.NodeUsage) (proto.HeartbeatResponse, error) {
	var resp proto.HeartbeatResponse
	leaving := n.isLeaving()
	err := postJSON(ctx, jc.client(), jc.GatewayURL+"/internal/v1/nodes/"+n.cfg.ID+"/heartbeat", tok, proto.HeartbeatRequest{
		Sandboxes:       n.Count(),
		CPUTemplate:     n.cpuTemplate(),
		SnapshotsShared: n.snapshotsShared(),
		SandboxIDs:      n.held(),
		Features:        proto.NodeFeatures,
		Resources:       n.resources(),
		Stored:          n.storedBytes(),
		Usage:           usage,
		States:          n.states(),
		Draining:        leaving,
		Closed:          n.entry().Closed,
		Moves:           n.moves.list(),
		Built:           built(),
		SleepAll:        n.sleepReport(),
	}, &resp)
	if err == nil && leaving {
		n.gatewayKnows()
	}
	return resp, err
}

func isAuthStatus(err error) bool {
	var se *statusErr
	return errors.As(err, &se) && (se.code == http.StatusNotFound || se.code == http.StatusUnauthorized)
}

func (n *Node) heartbeatLoop(ctx context.Context, jc JoinConfig, every time.Duration) {
	backoff := reconnectBackoffInitial
	var early earlyBeat
	t, due := time.NewTimer(every), time.Now().Add(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case tok := <-n.rejoin.refused:
			if early.wanted(tok, n.currentToken(), every) {
				if d := spread(); d < time.Until(due) {
					early.turn, due = due, time.Now().Add(d)
					t.Reset(d)
				}
			}
			continue
		case <-t.C:
		case <-n.endedNow: // the gateway still shows it as running
		}
		_, err := n.heartbeatOnce(ctx, jc)
		if isAuthStatus(err) {
			// The gateway restarted and forgot us (or the token was revoked):
			// register again.
			if _, rerr := n.Register(ctx, jc); rerr != nil {
				n.log.WarnContext(ctx, "re-register failed", "err", rerr)
				err = rerr
			} else {
				err = nil
			}
		} else if err != nil && ctx.Err() == nil {
			n.log.WarnContext(ctx, "heartbeat failed", "err", err)
		}
		wait := every
		if err != nil && ctx.Err() == nil {
			wait = backoff
			backoff = nextBackoff(backoff, reconnectBackoffMax)
		} else {
			backoff = reconnectBackoffInitial
			wait = early.succeeded(every)
		}
		due = time.Now().Add(wait)
		t.Reset(wait)
	}
}

// tunnelPool keeps `idle` parked outbound connections to the gateway. When
// the gateway takes one (it writes one byte), the node starts a
// replacement and serves HTTP on the taken connection. Failed dials and
// parked connections dropped right away retry with a bounded backoff.
//
// A parked tunnel that the gateway no longer answers on becomes a spare: another
// one is opened in its place, but it stays, because a request may be on its way
// in it if this is only an outage.
func (n *Node) tunnelPool(ctx context.Context, jc JoinConfig, idle int) {
	slots := make(chan struct{}, idle)
	spares := make(chan struct{}, maxSpareTunnels)
	handler := n.Handler()
	var failures atomic.Int32
	unused := &unusedTunnels{open: make(chan struct{}, maxTunnels)}
	n.unused.Store(unused)
	// A node that handed over opens no more, and keeps those it has: what the
	// gateway still sends through them goes on to the next process.
	var moved <-chan struct{}
	if n.dialing != nil {
		moved = n.dialing.Done()
	}
	for {
		extra := false // beside the idle ones, for a burst
		select {
		case <-ctx.Done():
			return
		case <-moved:
			return
		case slots <- struct{}{}:
			unused.add(1, 0)
		case <-unused.open: // want counted it
			extra = true
		}
		go func() {
			released := extra
			release := func() {
				if !released {
					released = true
					<-slots
				}
			}
			defer release()
			registered := n.rejoin.next()
			dialAt := time.Now()
			conn, err := n.dialTunnel(ctx, jc)
			if err != nil {
				unused.add(-1, 0)
				if !extra && ctx.Err() == nil {
					n.log.DebugContext(ctx, "tunnel dial failed", "err", err)
					pause(ctx, backoffFor(failures.Add(1)), registered)
				}
				return
			}
			unused.add(-1, 1)
			failures.Store(0)
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			var b [1]byte
			spare := false
			err = awaitClaim(conn, b[:], func() {
				if spare {
					return
				}
				select {
				case spares <- struct{}{}:
					spare = true
					release()
				default:
				}
			})
			if spare {
				<-spares
			}
			if err != nil {
				conn.Close()
				unused.add(0, -1)
				if !extra && ctx.Err() == nil && time.Since(dialAt) < time.Second {
					sleepCtx(ctx, backoffFor(failures.Add(1)))
				}
				return
			}
			unused.add(0, -1)
			unused.want(int(b[0]) - 1)
			release() // taken: let the pool open a replacement
			n.serveTunnel(conn, handler)
		}()
	}
}

// maxSpareTunnels bounds the parked tunnels kept beside those that were opened
// in their place: every outage that ends leaves a few, until they are taken. A
// gateway parks at most 64 tunnels of a node.
const maxSpareTunnels = 28

// claimPoll is how often a parked tunnel is looked at.
const claimPoll = time.Second

// awaitClaim reads the byte with which the gateway takes a parked tunnel. It
// calls silent, maybe more than once, while the gateway doesn't answer on it.
func awaitClaim(conn net.Conn, b []byte, silent func()) error {
	if !tcpalive.Watch(conn) {
		_, err := io.ReadFull(conn, b)
		return err
	}
	for {
		if err := conn.SetReadDeadline(time.Now().Add(claimPoll)); err != nil {
			return err
		}
		_, err := io.ReadFull(conn, b)
		if err == nil {
			return conn.SetReadDeadline(time.Time{})
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		if tcpalive.Silent(conn) {
			silent()
		}
	}
}

func (n *Node) dialTunnel(ctx context.Context, jc JoinConfig) (net.Conn, error) {
	u, err := url.Parse(jc.GatewayURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "https" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 20 * time.Second}
	var conn net.Conn
	if jc.Dial != nil {
		conn, err = jc.Dial(ctx)
	} else if u.Scheme == "https" {
		cfg := jc.TLSConfig.Clone()
		if cfg == nil {
			cfg = &tls.Config{}
		}
		if cfg.ServerName == "" {
			cfg.ServerName = u.Hostname()
		}
		td := tls.Dialer{NetDialer: &d, Config: cfg}
		conn, err = td.DialContext(ctx, "tcp", host)
	} else {
		conn, err = d.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, err
	}
	// A gateway that takes the connection and stays silent must not hold it.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	wait := jc.handshake
	if wait == 0 {
		wait = tunnelHandshake
	}
	if err := conn.SetDeadline(time.Now().Add(wait)); err != nil {
		conn.Close()
		return nil, err
	}
	tok := n.currentToken()
	fmt.Fprintf(conn, "GET %s/internal/v1/nodes/%s/tunnel HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n",
		u.EscapedPath(), n.cfg.ID, u.Host, tok, TunnelUpgrade)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	n.rejoin.tunnelAnswered(resp.StatusCode, tok)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("tunnel: gateway answered %s", resp.Status)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil { // it may stay parked for long
		conn.Close()
		return nil, err
	}
	return &readConn{Conn: conn, r: br}, nil
}

// maxTunnels bounds the tunnels that are being opened or parked, those of a
// burst with the idle ones.
const maxTunnels = 128

// unusedTunnels counts the tunnels that are being opened or parked, and asks for
// those that a burst needs beside the idle ones. The byte that takes a tunnel is
// one more than the number of requests that still wait for one. What they lack
// is opened at once and without a second try: the next byte says what is still
// missing.
type unusedTunnels struct {
	open    chan struct{} // one for each tunnel to open
	mu      sync.Mutex
	opening int // with those still in open
	parked  int
}

// want asks for tunnels until n are being opened.
func (u *unusedTunnels) want(n int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for range min(n-u.opening, maxTunnels-u.opening-u.parked) {
		u.opening++
		u.open <- struct{}{} // never full
	}
}

func (u *unusedTunnels) add(opening, parked int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.opening += opening
	u.parked += parked
}

// serveConn has srv serve HTTP/1.1 (keep-alive) on one connection until it
// closes.
func serveConn(c net.Conn, srv *http.Server) {
	ln := &oneConnListener{conn: c, done: make(chan struct{})}
	srv.Serve(ln)
}

type oneConnListener struct {
	conn   net.Conn
	once   sync.Once
	served bool
	done   chan struct{}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	if !l.served {
		l.served = true
		return &notifyConn{Conn: l.conn, l: l}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *oneConnListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

type notifyConn struct {
	net.Conn
	l *oneConnListener
}

func (c *notifyConn) NetConn() net.Conn { return c.Conn }

func (c *notifyConn) Close() error {
	err := c.Conn.Close()
	c.l.Close()
	return err
}

type readConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *readConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// NetConn is for tcpalive.
func (c *readConn) NetConn() net.Conn { return c.Conn }

type statusErr struct {
	code int
	msg  string
}

func (e *statusErr) Error() string { return fmt.Sprintf("http %d: %s", e.code, e.msg) }

func postJSON(ctx context.Context, hc *http.Client, u, bearer string, in, out any) error {
	return postJSONHeader(ctx, hc, u, bearer, "", in, out)
}

func postJSONHeader(ctx context.Context, hc *http.Client, u, bearer, nodeToken string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if nodeToken != "" {
		req.Header.Set(proto.HeaderNodeToken, nodeToken)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &statusErr{code: resp.StatusCode, msg: string(bytes.TrimSpace(msg))}
	}
	if out != nil {
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(b)) == 0 {
			return nil
		}
		return json.Unmarshal(b, out)
	}
	return nil
}

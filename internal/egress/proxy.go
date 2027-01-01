// Package egress is the host-side HTTP/HTTPS proxy every sandbox's outbound
// traffic goes through (vsock port 10001 in a VM; a loopback TCP listener in
// local dev, or a Unix socket for the local/gVisor egress binding). It
// enforces a domain allowlist, injects credentials so secrets never enter the
// sandbox, can upgrade http:// to https:// upstream for SDKs, and intercepts
// TLS for hosts with credentials using a per-sandbox CA.
//
// Plain HTTP requests (absolute-form, as sent to an HTTP proxy) are
// forwarded and can carry injected headers. Hosts listed in UpgradeHTTPS are
// forwarded as HTTPS upstream. HTTPS goes through CONNECT: for a host without
// credentials the tunnel is end to end (only the allowlist applies); for one
// with credentials the proxy terminates TLS towards the sandbox with a leaf
// signed by its per-sandbox CA, injects them, and forwards to the real host
// over TLS. When it can't, the request is refused, never tunnelled.
//
// Requests with injected credentials lose the authentication the sandbox put
// in them (inject.go), and the values are masked in the answers (mask.go).
package egress

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/transport"
)

// HeaderDenied marks answers the proxy itself produced on a deny.
const HeaderDenied = "X-Safepit-Egress"

// HeaderReason says why, for clients that don't show the body of a refused
// CONNECT.
const HeaderReason = "X-Safepit-Egress-Reason"

// ErrDenied is returned by Check for a destination outside the policy.
var ErrDenied = errors.New("egress: destination not allowed")

// idlePerHost is how many connections to one server stay open for the next
// requests of a sandbox. The default of net/http is 2, and what runs in
// parallel in a sandbox (an agent's calls to a model, the 15 downloads of npm)
// then made the others again each time, TLS included. After a minute without
// requests they are closed.
const idlePerHost = 16

// Proxy is an http.Handler implementing a forward proxy for one sandbox.
type Proxy struct {
	SandboxID string
	Logger    *slog.Logger

	// RefuseHost refuses, whatever the policy says, addresses that lead to
	// the node itself (loopback and the ones on its interfaces, public or
	// not), its link or the cloud's metadata service. The policy comes from
	// the sandbox's owner; these belong to who runs the node.
	RefuseHost bool

	// AllowPrivate opens private addresses to the policies that leave
	// block_private out. One that says true or false is followed.
	AllowPrivate bool

	// interfaceAddrs lists the node's own addresses; replaced in tests.
	interfaceAddrs func() ([]net.Addr, error)
	// connect makes the connection with a dialer set up by dial; replaced in
	// tests.
	connect func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error)

	mu      sync.RWMutex
	policy  proto.EgressPolicy
	tunnels map[*tunnel]struct{}

	// Resolver resolves upstream names; defaults to net.DefaultResolver.
	Resolver *net.Resolver
	dialer   net.Dialer
	tr       *http.Transport
	// UpstreamTLS optionally configures TLS connections to HTTPS upstreams
	// (e.g. custom RootCAs in tests); nil uses system roots.
	UpstreamTLS *tls.Config

	ca    *sandboxCA
	caErr error

	leavesMu sync.Mutex
	leaves   map[string]*tls.Certificate

	allowed atomic.Int64
	denied  atomic.Int64
	// Bytes: in = upstream -> guest, out = guest -> upstream. For plain and
	// intercepted HTTP these count body bytes; for CONNECT tunnels they
	// count every byte copied in the tunnel.
	bytesIn  atomic.Int64
	bytesOut atomic.Int64

	// blocked is what the allowlist refused (blocked.go); now is its clock,
	// replaced in tests.
	blocked blockedList
	now     func() time.Time
}

// New builds a proxy with a policy and a fresh per-sandbox CA (used only
// for hosts with credentials).
func New(sandboxID string, p *proto.EgressPolicy) *Proxy {
	px := &Proxy{SandboxID: sandboxID, Logger: slog.Default(), leaves: map[string]*tls.Certificate{}}
	if p != nil {
		px.policy = *p
	}
	px.dialer = net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	px.tr = &http.Transport{
		Proxy:               nil, // never chain to the host's own proxy settings
		DialContext:         px.dialTracked,
		DialTLSContext:      px.dialTLS,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: idlePerHost,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		// A model's answer can take minutes to start; a sandbox that gives up
		// closes its connection, which ends the request.
		ResponseHeaderTimeout: 15 * time.Minute,
		// Bodies go through as they are.
		DisableCompression: true,
	}
	px.ca, px.caErr = newSandboxCA(sandboxID)
	if px.caErr != nil && px.Logger != nil {
		px.Logger.Warn("egress: sandbox CA generation failed", "sandbox", sandboxID, "err", px.caErr)
	}
	return px
}

// CACertPEM returns the PEM of the per-sandbox CA certificate.
func (p *Proxy) CACertPEM() []byte {
	if p.ca == nil {
		return nil
	}
	return p.ca.pemCopy()
}

// SetPolicy replaces the policy (live, for running sandboxes). Connections
// the new policy does not allow are closed.
func (p *Proxy) SetPolicy(pol proto.EgressPolicy) {
	p.mu.Lock()
	p.policy = pol
	for t := range p.tunnels {
		if !p.permits(t) {
			t.close()
		}
	}
	p.mu.Unlock()
	p.forgetAllowed(&pol)
	p.tr.CloseIdleConnections()
}

// tunnel is an open CONNECT, or a connection that carries plain or intercepted
// requests to a server.
type tunnel struct {
	host  string
	up    net.Conn // nil when the proxy terminates the TLS
	guest net.Conn // nil for a connection to a server
}

func (t *tunnel) close() {
	if t.guest != nil {
		t.guest.Close()
	}
	if t.up != nil {
		t.up.Close()
	}
}

// permits reports whether the current policy allows t. Called with p.mu held.
func (p *Proxy) permits(t *tunnel) bool {
	if !allows(&p.policy, t.host) {
		return false
	}
	if t.up == nil {
		return true // its requests are checked one by one
	}
	if t.guest != nil && len(credentialsFor(&p.policy, t.host)) > 0 {
		return false // its requests would go out without the credential
	}
	a, ok := t.up.RemoteAddr().(*net.TCPAddr)
	return !ok || p.checkIP(&p.policy, a.IP) == nil
}

// track registers an open tunnel until the returned func is called. It
// returns nil when the policy changed meanwhile and no longer allows it.
func (p *Proxy) track(t *tunnel) (done func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.permits(t) {
		return nil
	}
	if p.tunnels == nil {
		p.tunnels = map[*tunnel]struct{}{}
	}
	p.tunnels[t] = struct{}{}
	return func() {
		p.mu.Lock()
		delete(p.tunnels, t)
		p.mu.Unlock()
	}
}

// trackedConn is a connection of the transport, in use or idle. The policy is
// followed on the connection inside, so closing that one doesn't come back here.
type trackedConn struct {
	net.Conn
	done func()
}

func (c *trackedConn) Close() error {
	c.done()
	return c.Conn.Close()
}

// dialTracked is dial for the transport: a new policy that does not allow the
// connection closes it, even in the middle of an answer.
func (p *Proxy) dialTracked(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := p.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		c.Close()
		return nil, err
	}
	done := p.track(&tunnel{host: host, up: c})
	if done == nil {
		c.Close()
		return nil, ErrDenied
	}
	return &trackedConn{Conn: c, done: done}, nil
}

// Policy returns a copy of the current policy.
func (p *Proxy) Policy() proto.EgressPolicy {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.policy
}

// Stats returns allowed/denied counters.
func (p *Proxy) Stats() (allowed, denied int64) { return p.allowed.Load(), p.denied.Load() }

// Bytes returns transferred bytes: in is upstream -> guest, out is
// guest -> upstream.
func (p *Proxy) Bytes() (in, out int64) { return p.bytesIn.Load(), p.bytesOut.Load() }

// Close closes the open tunnels and the upstream connections. The proxy
// can be used again afterwards.
func (p *Proxy) Close() {
	p.mu.Lock()
	for t := range p.tunnels {
		t.close()
	}
	p.mu.Unlock()
	p.tr.CloseIdleConnections()
}

// canonicalHost returns the one spelling hosts are compared in: an address as
// netip writes it, or a lower case ASCII name without its trailing dot. Any
// other host is refused, even by "*": what is compared here has to be what is
// dialed, and an IPv6 zone or a character that IDNA maps to another one would
// make them differ.
func canonicalHost(host string) (name string, isIP, ok bool) {
	if a, err := netip.ParseAddr(host); err == nil {
		return a.String(), true, a.Zone() == ""
	}
	b := []byte(strings.TrimSuffix(host, "."))
	label := 0 // length of the current label
	for i, c := range b {
		switch {
		case c == '.' && label > 0:
			label = 0
			continue
		case 'A' <= c && c <= 'Z':
			b[i] = c + 'a' - 'A'
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_':
		default:
			return "", false, false
		}
		label++
	}
	return string(b), false, label > 0
}

// Allowed reports whether host (without port) matches the allowlist: "*",
// "*.example.com" (the domain and everything under it), a name or an address.
func Allowed(allow []string, host string) bool {
	name, isIP, ok := canonicalHost(host)
	if !ok {
		return false
	}
	for _, a := range allow {
		a = strings.TrimSpace(a)
		if a == "*" {
			return true
		}
		domain, wild := strings.CutPrefix(a, "*.")
		domain, domainIP, ok := canonicalHost(domain)
		if !ok || isIP != domainIP || wild && isIP {
			continue
		}
		if name == domain || wild && strings.HasSuffix(name, "."+domain) {
			return true
		}
	}
	return false
}

// Check returns ErrDenied when host is outside the allowlist.
func (p *Proxy) Check(host string) error {
	if pol := p.Policy(); !allows(&pol, host) {
		return ErrDenied
	}
	return nil
}

// checkIP returns ErrDenied for an address sandboxes may not reach.
func (p *Proxy) checkIP(pol *proto.EgressPolicy, ip net.IP) error {
	switch {
	case p.RefuseHost && (isHost(ip) || p.isOwn(ip)):
		return fmt.Errorf("%w: it leads to the node itself or to cloud metadata", ErrDenied)
	case p.privateBlocked(pol) && isPrivate(ip):
		return fmt.Errorf("%w: it has a private address; the owner of the sandbox can allow those with "+
			`"block_private": false in its egress policy`, ErrDenied)
	}
	return nil
}

func (p *Proxy) privateBlocked(pol *proto.EgressPolicy) bool {
	if pol.BlockPrivate == nil && p.AllowPrivate {
		return false
	}
	return pol.PrivateBlocked()
}

// isOwn reports whether ip is on an interface of the node, where it listens
// too. The addresses are read every time: they change while the node runs.
func (p *Proxy) isOwn(ip net.IP) bool {
	list := net.InterfaceAddrs
	if p.interfaceAddrs != nil {
		list = p.interfaceAddrs
	}
	addrs, err := list()
	if err != nil {
		if p.Logger != nil {
			p.Logger.Error("egress: can't read the node's addresses, the connection is refused", "err", err)
		}
		return true
	}
	return hasAddr(addrs, ip)
}

// DialContext makes a connection as for the sandbox, without counting it: for
// what the node downloads itself, on somebody's word.
func (p *Proxy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dial(ctx, network, addr)
}

func (p *Proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	pol := p.Policy()
	if !allows(&pol, host) {
		return nil, ErrDenied
	}
	d := p.dialer
	d.Resolver = p.Resolver
	// The check is made on every address the dialer is about to connect to,
	// so DNS cannot change in between and the other addresses of the name are
	// still tried.
	d.Control = func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		return p.checkIP(&pol, ap.Addr().AsSlice())
	}
	if p.connect != nil {
		return p.connect(ctx, &d, network, addr)
	}
	return d.DialContext(ctx, network, addr)
}

// dialTLS dials the upstream through dial (allowlist + private-IP pinning)
// and completes the TLS handshake with the configured upstream TLS config.
func (p *Proxy) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	raw, err := p.dialTracked(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	cfg := &tls.Config{ServerName: host}
	if p.UpstreamTLS != nil {
		cfg = p.UpstreamTLS.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
	}
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return tc, nil
}

// ServeHTTP implements the forward proxy.
func (p *Proxy) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	if r.URL.Host == "" || !r.URL.IsAbs() {
		http.Error(w, "egress: this is a proxy; send absolute-form requests", http.StatusBadRequest)
		return
	}
	host := r.URL.Hostname()
	if err := p.Check(host); err != nil {
		port := r.URL.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[r.URL.Scheme]
		}
		p.deny(w, host, port)
		return
	}
	if refuseTrace(w, r) || p.refuseWebSocket(w, r, host) {
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	removeHopHeaders(out.Header)
	out.Header.Del("Proxy-Authorization")
	pol := p.Policy()
	if out.URL.Scheme == "http" && Allowed(pol.UpgradeHTTPS, host) {
		u := *out.URL
		u.Scheme = "https"
		if u.Port() == "80" {
			u.Host = strings.TrimSuffix(u.Host, ":80") // the default one, spelled out
		}
		out.URL = &u
	}
	p.forward(w, out, host)
}

// refuseTrace answers a TRACE: the server would send the request back,
// injected credentials included.
func refuseTrace(w http.ResponseWriter, r *http.Request) bool {
	if !strings.EqualFold(r.Method, http.MethodTrace) {
		return false
	}
	http.Error(w, "egress: TRACE is not allowed", http.StatusMethodNotAllowed)
	return true
}

// refuseWebSocket answers a client that wants a WebSocket to a host with a
// credential. The proxy reads requests one by one there and can't carry one:
// 426 is what clients that also speak plain HTTPS fall back to it for.
func (p *Proxy) refuseWebSocket(w http.ResponseWriter, r *http.Request, host string) bool {
	asked := slices.ContainsFunc(r.Header.Values("Upgrade"), func(v string) bool { return strings.Contains(strings.ToLower(v), "websocket") })
	if pol := p.Policy(); !asked || len(credentialsFor(&pol, host)) == 0 {
		return false
	}
	w.Header().Set("Upgrade", "HTTP/1.1")
	w.Header().Set("Connection", "Upgrade")
	http.Error(w, "egress: no WebSockets to "+host+", where the proxy adds a credential; use HTTPS requests", http.StatusUpgradeRequired)
	return true
}

// forward sends out, a request of the sandbox for host, with the credentials of
// the host, and copies the answer.
func (p *Proxy) forward(w http.ResponseWriter, out *http.Request, host string) {
	pol := p.Policy()
	if slices.ContainsFunc(credentialsFor(&pol, out.URL.Hostname()), func(c proto.Credential) bool { return c.Gone }) {
		p.refuse(w, host, "the secret that this sandbox used for "+host+" was deleted; have the owner of the sandbox store it again or change the sandbox's credentials")
		return
	}
	used, ok := inject(&pol, out)
	if !ok {
		p.refuse(w, host, "the credential for "+host+" is sent only over https; use an https:// URL, or have the owner "+
			`of the sandbox list the host in "upgrade_https" or set "allow_http": true on the credential`)
		return
	}
	if len(used) > 0 {
		p.logInjected(out, used)
		traceInjected(out, used)
	}
	mask := newMasker(used)
	if out.Body != nil {
		out.Body = &countingReadCloser{rc: out.Body, n: &p.bytesOut}
	}
	transport.FullDuplex(w)
	resp, err := p.tr.RoundTrip(out)
	if err != nil {
		if errors.Is(err, ErrDenied) {
			p.denyAddr(w, host, err)
			return
		}
		// The error may quote what the server sent.
		http.Error(w, "egress: upstream: "+mask.string(err.Error()), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	p.allowed.Add(1)
	p.copyResponse(w, out.Method, resp, mask)
}

func (p *Proxy) copyResponse(w http.ResponseWriter, method string, resp *http.Response, mask *masker) {
	// net/http panics on a status under 100, and nobody asked for the change
	// of protocol of a 101.
	if resp.StatusCode < 200 {
		http.Error(w, fmt.Sprintf("egress: upstream: invalid status %d", resp.StatusCode), http.StatusBadGateway)
		return
	}
	var body io.Reader = resp.Body
	if mask != nil && hasBody(method, resp.StatusCode) {
		var ok bool
		var err error
		if body, ok, err = readable(resp); !ok {
			http.Error(w, "egress: upstream: the answer has an encoding that was not asked for, so it can't be checked for the credential",
				http.StatusBadGateway)
			return
		} else if err != nil {
			http.Error(w, "egress: upstream: "+mask.string(err.Error()), http.StatusBadGateway)
			return
		}
	}
	removeHopHeaders(resp.Header)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, mask.string(v))
		}
	}
	w.WriteHeader(resp.StatusCode)
	dst := flushWriter{&countResponseWriter{ResponseWriter: w, n: &p.bytesIn}}
	if mask == nil {
		io.Copy(dst, body)
		return
	}
	mw := mask.writer(dst)
	_, err := io.Copy(mw, body)
	mw.Flush()
	if _, decoded := body.(*gzip.Reader); decoded && err != nil {
		// Decoded, an answer that was cut looks like a whole one.
		panic(http.ErrAbortHandler)
	}
}

// readable returns the body of an answer in a form the masker can search. ok
// is false for an encoding it can't read, which the request didn't ask for.
func readable(resp *http.Response) (body io.Reader, ok bool, err error) {
	switch strings.ToLower(strings.TrimSpace(strings.Join(resp.Header.Values("Content-Encoding"), ","))) {
	case "", "identity":
		return resp.Body, true, nil
	case "gzip", "x-gzip":
	default:
		return nil, false, nil
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil && err != io.EOF {
		return nil, true, err
	}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	if err == io.EOF {
		return http.NoBody, true, nil
	}
	return zr, true, nil
}

// hasBody reports whether the answer to a request with this method has one.
func hasBody(method string, status int) bool {
	return method != http.MethodHead && status != http.StatusNoContent && status != http.StatusNotModified
}

// logInjected is the audit trail of the credentials: where each one went,
// never its value. The path is the sandbox's and may hold anything.
func (p *Proxy) logInjected(r *http.Request, used []proto.Credential) {
	if p.Logger == nil {
		return
	}
	port := r.URL.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[r.URL.Scheme]
	}
	headers := make([]string, len(used))
	for i, c := range used {
		headers[i] = c.Header
	}
	p.Logger.Info("egress credential injected", "sandbox", p.SandboxID, "host", r.URL.Hostname(), "port", port,
		"method", r.Method, "headers", headers)
}

// deny answers for a host outside the allowlist, and remembers it.
func (p *Proxy) deny(w http.ResponseWriter, host, port string) {
	p.noteBlocked(host, port)
	reason := host + " is not in the sandbox allowlist"
	if _, _, ok := canonicalHost(host); !ok {
		reason = fmt.Sprintf("%q is not a host name; international names go in their ASCII form (xn--...)", host)
	}
	p.refuse(w, host, reason)
}

// denyAddr answers for a host refused while dialing: usually it is on the
// allowlist and its address is the problem.
func (p *Proxy) denyAddr(w http.ResponseWriter, host string, err error) {
	p.refuse(w, host, host+": "+err.Error())
}

func (p *Proxy) refuse(w http.ResponseWriter, host, reason string) {
	p.denied.Add(1)
	if p.Logger != nil {
		p.Logger.Info("egress denied", "sandbox", p.SandboxID, "host", host, "reason", reason)
	}
	w.Header().Set(HeaderDenied, "denied")
	w.Header().Set(HeaderReason, reason)
	http.Error(w, "egress: "+reason, http.StatusForbidden)
}

func (p *Proxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "egress: CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	if err := p.Check(host); err != nil {
		p.deny(w, host, port)
		return
	}
	if pol := p.Policy(); len(credentialsFor(&pol, host)) > 0 {
		if p.ca == nil {
			p.refuse(w, host, "the credential for "+host+" can't be added: the proxy has no certificate authority for this sandbox")
			return
		}
		p.serveIntercept(w, r, host, port)
		return
	}
	up, err := p.dial(r.Context(), "tcp", r.Host)
	if err != nil {
		if errors.Is(err, ErrDenied) {
			p.denyAddr(w, host, err)
			return
		}
		http.Error(w, "egress: upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "egress: hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	t := &tunnel{host: host, up: up, guest: client}
	defer t.close()
	done := p.track(t)
	if done == nil {
		return
	}
	defer done()
	p.allowed.Add(1)
	client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	down := &halfClosed{Conn: up}
	go func() {
		// Bytes the client sent after the CONNECT line, already buffered.
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			if wn, _ := up.Write(b); wn > 0 {
				p.bytesOut.Add(int64(wn))
			}
		}
		if _, err := io.Copy(&countingWriter{w: up, n: &p.bytesOut}, client); err != nil {
			t.close()
			return
		}
		closeWrite(up)
		down.start()
	}()
	io.Copy(&countingWriter{w: client, n: &p.bytesIn}, down)
}

// halfCloseIdle is how long a tunnel whose client finished sending waits for
// the next bytes of the server. The client may well be gone.
const halfCloseIdle = 5 * time.Minute

type halfClosed struct {
	net.Conn
	on atomic.Bool
}

func (h *halfClosed) start() {
	h.on.Store(true)
	h.SetReadDeadline(time.Now().Add(halfCloseIdle))
}

func (h *halfClosed) Read(p []byte) (int, error) {
	n, err := h.Conn.Read(p)
	if err == nil && h.on.Load() {
		h.SetReadDeadline(time.Now().Add(halfCloseIdle))
	}
	return n, err
}

// serveIntercept terminates the CONNECT tunnel's TLS with a leaf cert for
// host signed by the sandbox CA, then serves the inner HTTP/1.1 requests
// with credentials injected and forwarded to the real host over TLS.
func (p *Proxy) serveIntercept(w http.ResponseWriter, r *http.Request, host, port string) {
	cert, err := p.certFor(host)
	if err != nil {
		http.Error(w, "egress: intercept cert: "+err.Error(), http.StatusInternalServerError)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "egress: hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	done := p.track(&tunnel{host: host, guest: client})
	if done == nil {
		client.Close()
		return
	}
	defer done()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		client.Close()
		return
	}
	var conn net.Conn = client
	if buf.Reader.Buffered() > 0 {
		conn = &bufferedConn{Conn: client, r: buf.Reader}
	}
	tlsConn := tls.Server(conn, &tls.Config{
		Certificates: []tls.Certificate{*cert},
		MinVersion:   tls.VersionTLS12,
	})
	_ = tlsConn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		tlsConn.Close()
		return
	}
	_ = tlsConn.SetDeadline(time.Time{})

	target := net.JoinHostPort(host, port)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := p.Check(host); err != nil {
			p.deny(w, host, port)
			return
		}
		if refuseTrace(w, r) || p.refuseWebSocket(w, r, host) {
			return
		}
		// "GET https:https://other/path" and CONNECT put a name of the
		// sandbox's choice in the request line, next to the credentials.
		if r.URL.Opaque != "" || r.Method == http.MethodConnect {
			http.Error(w, "egress: the request needs a path", http.StatusBadRequest)
			return
		}
		out := r.Clone(r.Context())
		out.RequestURI = ""
		u := *r.URL
		u.Scheme = "https"
		u.Host = target
		out.URL = &u
		// Credentials were chosen for the CONNECT target; never forward an
		// inner Host header that names a different vhost (domain-fronting
		// style would send the target's credentials to another Host).
		out.Host = target
		removeHopHeaders(out.Header)
		out.Header.Del("Proxy-Authorization")
		p.forward(w, out, host)
	})
	serveSingleConn(tlsConn, p.tracedInner(r.Context(), handler))
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
		return
	}
	c.Close()
}

var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func removeHopHeaders(h http.Header) {
	for _, f := range h.Values("Connection") {
		for _, k := range strings.Split(f, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// countingWriter counts bytes written through it to the underlying writer.
type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

// countingReadCloser counts bytes read from a request body.
type countingReadCloser struct {
	rc io.ReadCloser
	n  *atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

func (c *countingReadCloser) Close() error { return c.rc.Close() }

type countResponseWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countResponseWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

func (c *countResponseWriter) Flush() {
	if fl, ok := c.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// oneConnListener hands out a single connection and then blocks until the
// listener is closed, so http.Server can serve an already-accepted conn.
type oneConnListener struct {
	mu    sync.Mutex
	conn  net.Conn
	done  chan struct{}
	close sync.Once
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error {
	l.close.Do(func() { close(l.done) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return tunnelAddr{} }

type tunnelAddr struct{}

func (tunnelAddr) Network() string { return "tcp" }
func (tunnelAddr) String() string  { return "intercepted" }

type notifyConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (c *notifyConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// serveSingleConn runs handler over one TLS connection until the client
// closes it (or it goes idle past the server's idle timeout).
func serveSingleConn(conn net.Conn, handler http.Handler) {
	done := make(chan struct{})
	nc := &notifyConn{Conn: conn, done: done}
	ln := &oneConnListener{conn: nc, done: make(chan struct{})}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-done
		ln.Close()
	}()
	_ = srv.Serve(ln)
	nc.Close()
}

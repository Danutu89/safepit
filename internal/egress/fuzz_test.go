package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// hostLabels is the second opinion on names: the labels of an ASCII host name,
// or nil for anything else, addresses included.
func hostLabels(s string) []string {
	if _, err := netip.ParseAddr(s); err == nil {
		return nil
	}
	if n := len(s); n > 0 && s[n-1] == '.' {
		s = s[:n-1]
	}
	labels := strings.Split(s, ".")
	for i, l := range labels {
		if l == "" {
			return nil
		}
		b := []byte(l)
		for j, c := range b {
			switch {
			case c >= 'A' && c <= 'Z':
				b[j] = c + 'a' - 'A'
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			default:
				return nil
			}
		}
		labels[i] = string(b)
	}
	return labels
}

// oracleAllowed says whether pattern covers host, comparing label by label
// from the right; an address only equals itself.
func oracleAllowed(pattern, host string) bool {
	pattern = strings.TrimSpace(pattern)
	if a, err := netip.ParseAddr(host); err == nil {
		b, err := netip.ParseAddr(pattern)
		return a.Zone() == "" && (pattern == "*" || err == nil && a == b)
	}
	h := hostLabels(host)
	if h == nil {
		return false
	}
	if pattern == "*" {
		return true
	}
	wild := strings.HasPrefix(pattern, "*.")
	p := hostLabels(strings.TrimPrefix(pattern, "*."))
	if p == nil || len(h) < len(p) || !wild && len(h) != len(p) {
		return false
	}
	for i := range p {
		if p[len(p)-1-i] != h[len(h)-1-i] {
			return false
		}
	}
	return true
}

func FuzzAllowed(f *testing.F) {
	for _, s := range [][2]string{
		{"api.github.com", "API.GitHub.com."}, {"*.example.com", "a.example.com"}, {"*.example.com", "example.com"},
		{"*.example.com", "evilexample.com"}, {"*", "x"}, {"*", ""}, {"*.", "a"}, {"*", "a..b"}, {" x.y ", "x.y"},
		{"1.1.1.1", "1.1.1.1"}, {"*.1.1.1", "1.1.1.1"}, {"2606:4700::1111", "2606:4700:0::1111"},
		{"*.example.com", "2606:4700::1111%.example.com"}, {"github.com", "g\u0130thub.com"}, {"k.io", "\u212a.io"},
		{"*.example.com", "1.1.1.1:80#.example.com"}, {"*", "fe80::1%lo"}, {"*", "xn--mnchen-3ya.de"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, pattern, host string) {
		got, want := Allowed([]string{pattern}, host), oracleAllowed(pattern, host)
		if got != want {
			t.Fatalf("Allowed(%q, %q) = %v, want %v", pattern, host, got, want)
		}
		if got && !Allowed([]string{"none.invalid", pattern}, strings.ToUpper(host)) {
			t.Fatalf("%q, %q: the case or another pattern matters", pattern, host)
		}
	})
}

// oracleAddr sorts an address by its octets: "host", "private" or "public".
func oracleAddr(b [16]byte) string {
	zero := func(from, to int) bool {
		for _, c := range b[from:to] {
			if c != 0 {
				return false
			}
		}
		return true
	}
	v4 := func(a, b, c, d byte) string {
		switch {
		case a == 0, a == 127, a == 169 && b == 254, a >= 224 && a < 240, a&b&c&d == 255,
			a == 100 && b == 100 && c == 100 && d == 200, a == 192 && b == 0 && c == 0 && d == 192,
			a == 168 && b == 63 && c == 129 && d == 16:
			return "host"
		case a == 10, a == 192 && b == 168, a == 172 && b/16 == 1, a == 100 && b/64 == 1,
			a == 192 && b == 0 && c == 0, a == 198 && b/2 == 9, a >= 240:
			return "private"
		}
		return "public"
	}
	hi := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	switch {
	case zero(0, 15) && b[15] <= 1:
		return "host"
	case zero(0, 10) && b[10] == 0xff && b[11] == 0xff, zero(0, 12), hi == 0x0064ff9b && zero(4, 12):
		return v4(b[12], b[13], b[14], b[15])
	case hi>>16 == 0x2002:
		return v4(b[2], b[3], b[4], b[5])
	case b[0] == 0xff, hi>>22 == 0xfe80>>6, hi == 0xfd000ec2,
		hi == 0xfd2000ce && zero(4, 14) && b[14] == 2 && b[15] == 0x54,
		hi == 0xfd0000c1 && zero(4, 12) && string(b[12:]) == "\xa9\xfe\xa9\xfe",
		hi == 0xfd000042 && zero(4, 15) && b[15] == 0x42:
		return "host"
	case hi>>25 == 0xfc>>1, hi>>22 == 0xfec0>>6, hi == 0x0064ff9b && b[4] == 0 && b[5] == 1:
		return "private"
	}
	return "public"
}

// FuzzCheckAddr: whichever way an address is written, the proxy refuses it by
// where its packets end up.
func FuzzCheckAddr(f *testing.F) {
	for _, s := range []string{
		"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.100.100.200", "192.0.0.192", "192.0.0.1", "168.63.129.16",
		"1.1.1.1", "203.0.113.7", "::", "::1", "fe80::1", "fd00:ec2::254", "fd20:ce::254", "fd00:c1::a9fe:a9fe",
		"fd00:42::42", "fd12::1", "64:ff9b::a00:1", "64:ff9b:1::1", "2002:7f00:1::", "2606:4700::1111", "fec0::1",
		"ff02::1", "::ffff:ffff",
	} {
		a := netip.MustParseAddr(s).As16()
		f.Add(a[:])
	}
	own := netip.MustParseAddr("203.0.113.7")
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) < 16 {
			return
		}
		a := netip.AddrFrom16([16]byte(raw[:16]))
		kind := oracleAddr(a.As16())
		forms := []netip.Addr{a, a.Unmap()}
		if a.Is4In6() {
			o := a.Unmap().As4()
			forms = append(forms, netip.AddrFrom16([16]byte{0, 0x64, 0xff, 0x9b, 12: o[0], o[1], o[2], o[3]}),
				netip.AddrFrom16([16]byte{0x20, 2, o[0], o[1], o[2], o[3], 15: 1}))
		}
		no := false
		for _, form := range forms {
			ip := net.IP(form.AsSlice())
			p := &Proxy{RefuseHost: true, interfaceAddrs: func() ([]net.Addr, error) {
				return []net.Addr{&net.IPNet{IP: own.AsSlice(), Mask: net.CIDRMask(24, 32)}}, nil
			}}
			isOwn := destination(form) == own
			closed := p.checkIP(&proto.EgressPolicy{}, ip) != nil
			open := p.checkIP(&proto.EgressPolicy{BlockPrivate: &no}, ip) != nil
			if closed != (kind != "public" || isOwn) || open != (kind == "host" || isOwn) {
				t.Fatalf("%v (%s, own %v): refused %v, with private addresses allowed %v", form, kind, isOwn, closed, open)
			}
		}
	})
}

const (
	fuzzSecret     = "s3cr3t-of-api-example-com"
	fuzzHTTPSecret = "s3cr3t-of-plain-example-org"
)

// fuzzWorld is a proxy between a hostile sandbox and servers that check what
// they get. Nothing leaves the process.
type fuzzWorld struct {
	p         *Proxy
	intercept bool
	tunnel    bool   // the sandbox talks through a CONNECT the proxy doesn't open
	answer    []byte // what the servers send instead of a proper answer

	inFlight atomic.Int64
	mu       sync.Mutex
	problems []string
	requests int
	wg       sync.WaitGroup
}

func (w *fuzzWorld) problem(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.problems = append(w.problems, fmt.Sprintf(format, args...))
}

var fuzzUpstreamCert = sync.OnceValues(func() (*tls.Certificate, error) {
	ca, err := newSandboxCA("upstream")
	if err != nil {
		return nil, err
	}
	return ca.leafFor("any.example")
})

func newFuzzWorld(open, intercept bool, answer []byte) *fuzzWorld {
	pol := proto.EgressPolicy{
		AllowDomains: []string{"api.example.com", "*.wild.example.net", "plain.example.org", "private.example.net"},
		Credentials: []proto.Credential{
			{Domain: "api.example.com", Header: "X-Api-Key", Value: fuzzSecret},
			{Domain: "plain.example.org", Header: "Authorization", Value: fuzzHTTPSecret, AllowHTTP: true},
		},
		UpgradeHTTPS: []string{"*.wild.example.net"},
		InterceptTLS: intercept,
	}
	if open {
		pol.AllowDomains = append(pol.AllowDomains, "*")
	}
	w := &fuzzWorld{p: New("fuzz", &pol), intercept: intercept, answer: answer}
	w.p.Logger = slog.New(slog.DiscardHandler)
	w.p.RefuseHost = true
	w.p.interfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	w.p.UpstreamTLS = &tls.Config{InsecureSkipVerify: true}
	w.p.connect = w.connect
	return w
}

// connect stands in for the resolver and the network.
func (w *fuzzWorld) connect(_ context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		ip = netip.MustParseAddr("93.184.216.34")
		if strings.EqualFold(strings.TrimSuffix(host, "."), "private.example.net") {
			ip = netip.MustParseAddr("10.0.0.1")
		}
	}
	ap := netip.AddrPortFrom(ip, uint16(n))
	if err := d.Control(network, ap.String(), nil); err != nil {
		return nil, err
	}
	allowed := false
	for _, pat := range w.p.Policy().AllowDomains {
		allowed = allowed || oracleAllowed(pat, host)
	}
	if !allowed {
		w.problem("dialed %q, which the policy doesn't allow", addr)
	}
	if oracleAddr(ip.As16()) != "public" {
		w.problem("dialed the address %v for %q", ip, addr)
	}
	here, there := memPair(net.TCPAddrFromAddrPort(ap), nil)
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer there.Close()
		w.serve(there, host, port)
	}()
	return here, nil
}

// serve is an upstream: it speaks TLS when the client does, and checks every
// request with its own strict reader.
func (w *fuzzWorld) serve(c *memConn, host, port string) {
	br := bufio.NewReader(c)
	var out io.Writer = c
	secure := false
	if b, err := br.Peek(1); err != nil {
		return
	} else if b[0] == 0x16 {
		cert, err := fuzzUpstreamCert()
		if err != nil {
			w.problem("%v", err)
			return
		}
		tc := tls.Server(&bufferedConn{Conn: c, r: br}, &tls.Config{Certificates: []tls.Certificate{*cert}})
		if tc.Handshake() != nil {
			return
		}
		secure, out, br = true, tc, bufio.NewReader(tc)
	}
	// What goes through a tunnel the proxy doesn't open is the sandbox's own.
	tunnel := w.tunnel || w.intercept && !oracleAllowed("api.example.com", host) && !oracleAllowed("plain.example.org", host)
	for {
		h, err := readStrict(br)
		if h != nil {
			w.mu.Lock()
			w.requests++
			w.mu.Unlock()
			w.checkSecrets(h, host, port, secure)
			if !tunnel {
				w.checkRequest(h, host, port)
			}
		}
		if err != nil {
			if errors.Is(err, errNotStrict) && !tunnel {
				w.problem("%s got a request that isn't well formed: %v", host, err)
			}
			return
		}
		answer := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"
		if len(w.answer) > 0 {
			answer = string(w.answer)
		}
		if _, err := io.WriteString(out, answer); err != nil || len(w.answer) > 0 {
			return
		}
	}
}

func (w *fuzzWorld) checkSecrets(h *strictRequest, host, port string, secure bool) {
	raw := h.target + "\n" + strings.Join(h.lines, "\n")
	if strings.Contains(raw, fuzzSecret) && (!oracleAllowed("api.example.com", host) || !secure) {
		w.problem("the credential of api.example.com went to %s:%s, tls %v", host, port, secure)
	}
	if strings.Contains(raw, fuzzHTTPSecret) && !oracleAllowed("plain.example.org", host) {
		w.problem("the credential of plain.example.org went to %s:%s", host, port)
	}
}

func (w *fuzzWorld) checkRequest(h *strictRequest, host, port string) {
	if v := h.values("x-api-key"); oracleAllowed("api.example.com", host) && (len(v) != 1 || v[0] != fuzzSecret) {
		w.problem("%s got %q as credential", host, v)
	}
	if v := h.values("authorization"); oracleAllowed("api.example.com", host) && len(v) != 0 {
		w.problem("%s got the sandbox's own %q", host, v)
	}
	if v := h.values("authorization"); oracleAllowed("plain.example.org", host) && (len(v) != 1 || v[0] != fuzzHTTPSecret) {
		w.problem("%s got %q as credential", host, v)
	}
	hosts := h.values("host")
	if len(hosts) != 1 {
		w.problem("%s got the hosts %q", host, hosts)
		return
	}
	named, namedPort, err := net.SplitHostPort(hosts[0])
	if err != nil {
		named, namedPort = strings.Trim(hosts[0], "[]"), ""
	}
	if !strings.EqualFold(strings.TrimSuffix(named, "."), strings.TrimSuffix(host, ".")) {
		w.problem("%s got a request for the host %q", host, hosts[0])
	}
	// Port 80 becomes 443 by the upgrade to https.
	if namedPort != "" && namedPort != port && !(namedPort == "80" && port == "443") {
		w.problem("port %s got a request for %q", port, hosts[0])
	}
	if !strings.HasPrefix(h.target, "/") && h.target != "*" {
		w.problem("%s got the target %q", host, h.target)
	}
	if strings.EqualFold(h.method, "TRACE") {
		w.problem("%s got a TRACE", host)
	}
}

// strictRequest is a request as the pickiest server reads it.
type strictRequest struct {
	method, target string
	lines          []string // header lines
}

func (h *strictRequest) values(name string) []string {
	var out []string
	for _, l := range h.lines {
		if k, v, _ := strings.Cut(l, ":"); strings.EqualFold(k, name) {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

var errNotStrict = errors.New("not strict")

func notStrict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errNotStrict, fmt.Sprintf(format, args...))
}

func readLine(br *bufio.Reader) (string, error) {
	l, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	l, ok := strings.CutSuffix(l, "\r\n")
	if !ok || strings.ContainsAny(l, "\r\x00") {
		return "", notStrict("line %q", l)
	}
	return l, nil
}

// readStrict reads one request and drops its body. A connection cut in the
// middle is not a problem; anything two servers could read differently is.
func readStrict(br *bufio.Reader) (*strictRequest, error) {
	first, err := readLine(br)
	if err != nil {
		return nil, err
	}
	f := strings.Split(first, " ")
	if len(f) != 3 || f[0] == "" || f[1] == "" || f[2] != "HTTP/1.1" {
		return nil, notStrict("request line %q", first)
	}
	h := &strictRequest{method: f[0], target: f[1]}
	for {
		l, err := readLine(br)
		if err != nil {
			return nil, err
		}
		if l == "" {
			break
		}
		if k, _, ok := strings.Cut(l, ":"); !ok || k == "" || strings.ContainsAny(k, " \t\"(),/:;<=>?@[\\]{}") {
			return nil, notStrict("header %q", l)
		}
		h.lines = append(h.lines, l)
	}
	cl, te := h.values("content-length"), h.values("transfer-encoding")
	switch {
	case len(cl)+len(te) > 1:
		return h, notStrict("length %q and encoding %q", cl, te)
	case len(cl) == 1:
		n, err := strconv.ParseUint(cl[0], 10, 63)
		if err != nil {
			return h, notStrict("length %q", cl)
		}
		if _, err := io.CopyN(io.Discard, br, int64(n)); err != nil {
			return h, err
		}
	case len(te) == 1:
		if te[0] != "chunked" {
			return h, notStrict("encoding %q", te)
		}
		return h, skipChunks(br)
	}
	return h, nil
}

func skipChunks(br *bufio.Reader) error {
	for {
		l, err := readLine(br)
		if err != nil {
			return err
		}
		n, err := strconv.ParseUint(l, 16, 31)
		if err != nil {
			return notStrict("chunk size %q", l)
		}
		if n == 0 {
			break
		}
		if _, err := io.CopyN(io.Discard, br, int64(n)); err != nil {
			return err
		}
		if l, err := readLine(br); err != nil {
			return err
		} else if l != "" {
			return notStrict("%q after a chunk", l)
		}
	}
	for {
		l, err := readLine(br)
		if err != nil || l == "" {
			return err
		}
		k, _, _ := strings.Cut(l, ":")
		switch textproto.CanonicalMIMEHeaderKey(k) {
		case "Transfer-Encoding", "Content-Length", "Host", "Trailer":
			return notStrict("trailer %q", l)
		}
	}
}

// guest lets a hostile sandbox talk to the proxy and returns what it got. With
// a target it opens a tunnel first, and sends raw inside TLS for sni.
func (w *fuzzWorld) guest(target, sni string, raw []byte) (got []byte) {
	client, server := memPair(nil, &net.TCPAddr{})
	server.r.busy = func() bool { return w.inFlight.Load() > 0 }
	server.r.unsaid = true
	ln := &oneConnListener{conn: server, done: make(chan struct{})}
	srv := &http.Server{
		ReadHeaderTimeout: time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0),
		Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			w.wg.Add(1)
			defer w.wg.Done()
			w.inFlight.Add(1)
			defer w.inFlight.Add(-1)
			w.p.ServeHTTP(rw, r)
		}),
	}
	go srv.Serve(ln)
	defer func() {
		client.Close()
		srv.Close()
		// Upstream connections still in use become idle a moment later.
		ended := make(chan struct{})
		go func() { w.wg.Wait(); close(ended) }()
		for i := 0; ; i++ {
			w.p.Close()
			select {
			case <-ended:
				return
			case <-time.After(time.Millisecond):
			}
			if i == 20_000 {
				w.problem("a request or an upstream connection never ends")
				return
			}
		}
	}()

	client.SetReadDeadline(time.Now().Add(20 * time.Second))
	var conn net.Conn = client
	if target != "" {
		fmt.Fprintf(client, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		br := bufio.NewReader(client)
		resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
		if err != nil || resp.StatusCode != 200 {
			return nil
		}
		tc := tls.Client(&bufferedConn{Conn: client, r: br}, &tls.Config{ServerName: sni, InsecureSkipVerify: true})
		if tc.Handshake() != nil {
			return nil
		}
		conn = tc
	}
	conn.Write(raw)
	server.r.set(func() { server.r.unsaid = false })
	got, err := io.ReadAll(conn)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		w.problem("the proxy hangs")
	}
	return got
}

func (w *fuzzWorld) report(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.problems {
		t.Error(p)
	}
}

// FuzzProxyRequest: whatever a sandbox sends, a server gets only well formed
// requests, meant for it, that the policy allows, with its own credential.
func FuzzProxyRequest(f *testing.F) {
	for _, s := range []string{
		"GET http://plain.example.org/x HTTP/1.1\r\nHost: evil.example\r\nAuthorization: mine\r\n\r\n",
		"GET http://api.example.com/ HTTP/1.1\r\nHost: api.example.com\r\n\r\n",
		"GET https://api.example.com/ HTTP/1.1\r\nHost: a\r\nX-Api-Key: a\r\nx-api-key: b\r\nConnection: X-Api-Key\r\n\r\n",
		"POST http://a.wild.example.net/ HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\nGET http://evil/ HTTP/1.1\r\n\r\n",
		"POST http://plain.example.org/ HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nTrailer: Authorization\r\n\r\n3;x=y\r\nabc\r\n0\r\nAuthorization: z\r\n\r\n",
		"POST http://plain.example.org/ HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\nabcGET http://plain.example.org/2 HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET http://[2606:4700::1111%25.wild.example.net]/ HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET http://private.example.net/ HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET https://ap%C4%B0.example.com/ HTTP/1.1\r\nHost: a\r\n\r\n",
		"CONNECT a.wild.example.net:443 HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET http://169.254.169.254/latest HTTP/1.1\r\nHost: a\r\n\r\n",
		"OPTIONS http://plain.example.org HTTP/1.1\r\nHost: a\r\n\r\n",
		"TRACE http://plain.example.org/ HTTP/1.0\r\n\r\n",
		"GET http://u:p@plain.example.org:80/?q=%0d%0a#f HTTP/1.1\r\nHost: a\r\nUpgrade: h2c\r\nConnection: Upgrade, close\r\nExpect: 100-continue\r\n\r\n",
	} {
		f.Add([]byte(s), false)
		f.Add([]byte(s), true)
	}
	f.Fuzz(func(t *testing.T, raw []byte, open bool) {
		i := bytes.Index(raw, []byte("CONNECT"))
		if i > 0 {
			return // the bytes in a tunnel are the sandbox's own
		}
		w := newFuzzWorld(open, false, nil)
		w.tunnel = i == 0 // only where it leads counts
		w.guest("", "", raw)
		w.report(t)
	})
}

// FuzzIntercept: the same inside an intercepted tunnel, where the name in the
// CONNECT, the one in the TLS handshake and the Host header may all differ.
func FuzzIntercept(f *testing.F) {
	for _, s := range [][3]string{
		{"api.example.com:443", "api.example.com", "GET / HTTP/1.1\r\nHost: api.example.com\r\n\r\n"},
		{"api.example.com:443", "evil.example", "GET /x HTTP/1.1\r\nHost: evil.example\r\nX-Api-Key: mine\r\n\r\n"},
		{"API.example.com.:8443", "x", "GET https://evil.example/x HTTP/1.1\r\nHost: evil.example\r\n\r\n"},
		{"api.example.com:443", "x", "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nContent-Length: 1\r\n\r\n1\r\na\r\n0\r\n\r\n"},
		{"api.example.com:443", "x", "OPTIONS * HTTP/1.1\r\nHost: a\r\n\r\nGET / HTTP/1.1\r\nHost: b\r\n\r\n"},
		{"ap%C4%B0.example.com:443", "x", "GET / HTTP/1.1\r\nHost: a\r\n\r\n"},
		{"ap\u0130.example.com:443", "x", "GET / HTTP/1.1\r\nHost: a\r\n\r\n"},
		{"api.example.com:443", "x", "GET https:https://evil.example/b HTTP/1.1\r\nHost: a\r\n\r\n"},
		{"api.example.com:443", "x", "CONNECT evil.example:443 HTTP/1.1\r\nHost: a\r\n\r\n"},
	} {
		f.Add(s[0], s[1], []byte(s[2]), true)
		f.Add(s[0], s[1], []byte(s[2]), false)
	}
	f.Fuzz(func(t *testing.T, target, sni string, raw []byte, open bool) {
		if target == "" || strings.ContainsAny(target, " \r\n") {
			return
		}
		w := newFuzzWorld(open, true, nil)
		w.guest(target, sni, raw)
		w.report(t)
	})
}

// FuzzProxyResponse: whatever a server answers, the sandbox gets at most one
// well formed answer per request, never with the credential in it, and the
// proxy comes back.
func FuzzProxyResponse(f *testing.F) {
	for _, s := range []string{
		"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok",
		"HTTP/1.1 200 OK\r\nContent-Length: 200\r\n\r\nok",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X\r\n\r\n2\r\nok\r\n0\r\nX: y\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Length: 5\r\n\r\n2\r\nok\r\nzz",
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\nraw",
		"HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 204 No Content\r\nContent-Length: 4\r\n\r\nabcd",
		"HTTP/1.0 302 Found\r\nLocation: http://169.254.169.254/\r\nX-Safepit-Egress: denied\r\n\r\n",
		"HTTP/1.1 200 OK\r\nX-Echo: " + fuzzHTTPSecret + "\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n" + fuzzHTTPSecret[:5] + "\r\n" +
			fmt.Sprintf("%x", len(fuzzHTTPSecret)-5) + "\r\n" + fuzzHTTPSecret[5:] + "\r\n0\r\n\r\n",
		"HTTP/1.1 " + fuzzHTTPSecret + "\r\n\r\n", fuzzHTTPSecret + "\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nContent-Length: 2\r\n\r\nok",
		"HTTP/1.1 999 \r\n\r\n", "HTTP/1.1 304 Not Modified\r\nContent-Length: 9\r\n\r\n", "garbage",
	} {
		f.Add([]byte(s))
	}
	const n = 2
	req := strings.Repeat("GET http://plain.example.org/x HTTP/1.1\r\nHost: plain.example.org\r\n\r\n", n)
	f.Fuzz(func(t *testing.T, answer []byte) {
		w := newFuzzWorld(false, false, answer)
		got := w.guest("", "", []byte(req))
		w.report(t)
		if bytes.Contains(got, []byte(fuzzHTTPSecret)) {
			t.Fatal("the sandbox got the credential back")
		}
		br := bufio.NewReader(bytes.NewReader(got))
		finals := 0
		for {
			if _, err := br.Peek(1); err != nil {
				break
			}
			resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
			if err != nil {
				t.Fatalf("answer %d is malformed: %v\n%q", finals, err, got)
			}
			if resp.StatusCode >= 200 || resp.StatusCode == 101 {
				finals++
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				break // cut, as the server's was
			}
		}
		if finals > n || finals == 0 {
			t.Fatalf("%d answers to %d requests\n%q", finals, n, got)
		}
	})
}

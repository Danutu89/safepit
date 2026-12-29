package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func localPolicy(creds ...proto.Credential) *proto.EgressPolicy {
	return &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate, Credentials: creds}
}

// closedPort is an address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// waitClosed waits until n connections of an echoServer ended.
func waitClosed(t *testing.T, closed *atomic.Int64, n int64) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); closed.Load() < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections to the server ended, want %d: the proxy keeps the others", closed.Load(), n)
		}
	}
}

// A CONNECT that can't work gets an answer of its own: only what the policy
// refuses says "denied" and is counted so.
func TestConnectErrors(t *testing.T) {
	p := New("sb1", localPolicy())
	defer p.Close()
	ps := httptest.NewServer(p)
	defer ps.Close()
	for name, c := range map[string]struct {
		target string
		status int
		denied string
	}{
		"no port":        {"127.0.0.1", http.StatusBadRequest, ""},
		"nobody listens": {closedPort(t), http.StatusBadGateway, ""},
		"another host":   {"example.com:443", http.StatusForbidden, "denied"},
	} {
		t.Run(name, func(t *testing.T) {
			_, before := p.Stats()
			conn, err := net.Dial("tcp", ps.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			io.WriteString(conn, "CONNECT "+c.target+" HTTP/1.1\r\nHost: "+c.target+"\r\n\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != c.status || resp.Header.Get(HeaderDenied) != c.denied {
				t.Errorf("status %d, denied %q; want %d and %q", resp.StatusCode, resp.Header.Get(HeaderDenied), c.status, c.denied)
			}
			if _, after := p.Stats(); (after > before) != (c.denied != "") {
				t.Errorf("counted as denied: %v", after > before)
			}
		})
	}
}

// Requests for the proxy itself are not sent anywhere.
func TestOriginFormIsRefused(t *testing.T) {
	p := New("sb1", localPolicy())
	defer p.Close()
	ps := httptest.NewServer(p)
	defer ps.Close()
	resp, err := http.Get(ps.URL + "/v1/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "absolute-form") {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
}

// hijacker is a ResponseWriter whose connection is taken by hijack.
type hijacker struct {
	*httptest.ResponseRecorder
	hijack func() (net.Conn, *bufio.ReadWriter, error)
}

func (h hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return h.hijack() }

func connectRequest(addr string) *http.Request {
	r := httptest.NewRequest(http.MethodConnect, "http://"+addr, nil)
	r.Host = addr
	return r
}

// A tunnel that can't start doesn't keep its connection to the server.
func TestConnectWithoutTheClientsConnection(t *testing.T) {
	for name, creds := range map[string][]proto.Credential{"tunnel": nil, "intercepted": {bearer(canary)}} {
		t.Run(name, func(t *testing.T) {
			addr, closed := echoServer(t)
			p := New("sb1", localPolicy(creds...))
			defer p.Close()

			rec := httptest.NewRecorder()
			p.ServeHTTP(struct{ http.ResponseWriter }{rec}, connectRequest(addr))
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("without hijacking: %d", rec.Code)
			}
			h := hijacker{httptest.NewRecorder(), func() (net.Conn, *bufio.ReadWriter, error) {
				return nil, nil, errors.New("gone")
			}}
			p.ServeHTTP(h, connectRequest(addr))
			if creds == nil {
				waitClosed(t, closed, 2)
			}
			if allowed, _ := p.Stats(); allowed != 0 {
				t.Errorf("%d counted as allowed", allowed)
			}
		})
	}
}

// The policy may change between the check of a CONNECT and its tunnel: the
// client then gets a closed connection, not a tunnel the policy doesn't allow.
func TestPolicyChangesWhileTheTunnelOpens(t *testing.T) {
	for name, creds := range map[string][]proto.Credential{"tunnel": nil, "intercepted": {bearer(canary)}} {
		t.Run(name, func(t *testing.T) {
			addr, closed := echoServer(t)
			p := New("sb1", localPolicy(creds...))
			defer p.Close()
			guest, end := net.Pipe()
			defer guest.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.ServeHTTP(hijacker{httptest.NewRecorder(), func() (net.Conn, *bufio.ReadWriter, error) {
					p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"example.com"}})
					return end, bufio.NewReadWriter(bufio.NewReader(end), bufio.NewWriter(end)), nil
				}}, connectRequest(addr))
			}()
			guest.SetDeadline(time.Now().Add(5 * time.Second))
			if b, err := io.ReadAll(guest); err != nil || len(b) != 0 {
				t.Errorf("the client got %q, %v; want its connection closed", b, err)
			}
			<-done
			if creds == nil {
				waitClosed(t, closed, 1)
			}
			if allowed, _ := p.Stats(); allowed != 0 {
				t.Errorf("%d counted as allowed", allowed)
			}
		})
	}
}

// The same for the connection of a plain request.
func TestPolicyChangesWhileARequestConnects(t *testing.T) {
	addr, closed := echoServer(t)
	p := New("sb1", localPolicy())
	p.connect = func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
		c, err := d.DialContext(ctx, network, addr)
		p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"example.com"}})
		return c, err
	}
	resp, err := proxyClient(t, p).Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(HeaderDenied) != "denied" {
		t.Errorf("status %d, denied %q", resp.StatusCode, resp.Header.Get(HeaderDenied))
	}
	waitClosed(t, closed, 1)
}

// A client that is gone by the time the proxy answers its CONNECT ends the
// intercepted tunnel at once.
func TestInterceptedClientIsGone(t *testing.T) {
	p := New("sb1", localPolicy(bearer(canary)))
	defer p.Close()
	guest, end := net.Pipe()
	guest.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ServeHTTP(hijacker{httptest.NewRecorder(), func() (net.Conn, *bufio.ReadWriter, error) {
			return end, bufio.NewReadWriter(bufio.NewReader(end), bufio.NewWriter(end)), nil
		}}, connectRequest("127.0.0.1:443"))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy still waits for the client")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.tunnels) != 0 {
		t.Errorf("%d tunnels still open", len(p.tunnels))
	}
}

// eagerConn sends a CONNECT together with the first bytes of the TLS
// handshake, and drops the answer to it.
type eagerConn struct {
	net.Conn
	connect string
	br      *bufio.Reader
}

func (c *eagerConn) Write(b []byte) (int, error) {
	if c.connect == "" {
		return c.Conn.Write(b)
	}
	_, err := c.Conn.Write(append([]byte(c.connect), b...))
	c.connect = ""
	return len(b), err
}

func (c *eagerConn) Read(b []byte) (int, error) {
	if c.br == nil {
		c.br = bufio.NewReader(c.Conn)
		resp, err := http.ReadResponse(c.br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			return 0, err
		}
		if resp.StatusCode != http.StatusOK {
			return 0, errors.New(resp.Status)
		}
	}
	return c.br.Read(b)
}

// What a client sends before it has the answer to its CONNECT is not lost, and
// goes out with the credential like any other request.
func TestClientThatDoesNotWaitForTheTunnel(t *testing.T) {
	got := make(chan string, 1)
	up := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header.Get("Authorization") }))
	defer up.Close()
	p, _, _ := injecting(t, up, bearer(canary))
	ps := httptest.NewServer(p)
	defer ps.Close()
	conn, err := net.Dial("tcp", ps.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	target := up.Listener.Addr().String()
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(p.CACertPEM())
	tc := tls.Client(&eagerConn{Conn: conn, connect: "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"},
		&tls.Config{RootCAs: ca, ServerName: "127.0.0.1"})
	if _, err := io.WriteString(tc, "GET / HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%v %v", resp, err)
	}
	if v := <-got; v != "Bearer "+canary {
		t.Errorf("the server got the credential: %v", v != "")
	}
}

func TestTraceIsRefusedInsideAnInterceptedTunnel(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the TRACE went out") }))
	defer up.Close()
	_, c, _ := injecting(t, up, bearer(canary))
	req, err := http.NewRequest(http.MethodTrace, up.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status %d", resp.StatusCode)
	}
}

// The credential goes only to a server that proves who it is.
func TestCredentialNeedsATrustedServer(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the request went out") }))
	ended := make(chan struct{}, 8)
	up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			ended <- struct{}{}
		}
	}
	up.StartTLS()
	defer up.Close()
	p, c, _ := injecting(t, up, bearer(canary))
	p.UpstreamTLS = &tls.Config{RootCAs: x509.NewCertPool()}
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(b), canary) {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the connection to the server stays open")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for tn := range p.tunnels {
		if tn.up != nil {
			t.Error("the connection to the server is still tracked")
		}
	}
}

// An answer that says it is compressed and has no body is an empty answer.
func TestEmptyCompressedAnswer(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	_, c, _ := injecting(t, up, bearer(canary))
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || len(b) != 0 || resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("%d, %d bytes, encoding %q, %v", resp.StatusCode, len(b), resp.Header.Get("Content-Encoding"), err)
	}
}

// What the node downloads itself follows the policy too.
func TestDialContextFollowsThePolicy(t *testing.T) {
	addr, _ := echoServer(t)
	p := New("sb1", localPolicy())
	defer p.Close()
	c, err := p.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := p.DialContext(t.Context(), "tcp", "example.com:443"); !errors.Is(err, ErrDenied) {
		t.Errorf("another host: %v", err)
	}
	if _, err := p.DialContext(t.Context(), "tcp", "127.0.0.1"); err == nil || errors.Is(err, ErrDenied) {
		t.Errorf("no port: %v", err)
	}
	p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}})
	if _, err := p.DialContext(t.Context(), "tcp", addr); !errors.Is(err, ErrDenied) {
		t.Errorf("a private address: %v", err)
	}
}

// Without its CA a proxy has nothing to give to the guest or to the next
// process, and signs nothing.
func TestProxyWithoutACA(t *testing.T) {
	p := New("sb1", localPolicy(bearer(canary)))
	defer p.Close()
	p.ca = nil
	if b := p.CACertPEM(); b != nil {
		t.Errorf("a certificate of %d bytes", len(b))
	}
	if b, err := p.CAState(); b != nil || err != nil {
		t.Errorf("a state of %d bytes, %v", len(b), err)
	}
	if _, err := p.certFor("127.0.0.1"); !errors.Is(err, errNoCA) {
		t.Errorf("err = %v", err)
	}
	p.caErr = errors.New("no randomness")
	if _, err := p.certFor("127.0.0.1"); !errors.Is(err, p.caErr) {
		t.Errorf("err = %v, want why there is none", err)
	}
}

// A saved CA whose certificate can't sign, or whose parts are broken, is not
// used: the guest would refuse every certificate.
func TestSavedCAWithBrokenParts(t *testing.T) {
	good, err := New("sb1", nil).CAState()
	if err != nil {
		t.Fatal(err)
	}
	certBlock, rest := pem.Decode(good)
	keyBlock, _ := pem.Decode(rest)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	leaf, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	state := func(cert, key []byte) []byte {
		return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: key})...)
	}
	if _, err := NewWithCA("sb1", nil, state(certBlock.Bytes, keyBlock.Bytes)); err != nil {
		t.Fatalf("the good one: %v", err)
	}
	for name, s := range map[string][]byte{
		"broken certificate": state(certBlock.Bytes[:20], keyBlock.Bytes),
		"broken key":         state(certBlock.Bytes, keyBlock.Bytes[:20]),
		"not a CA":           state(leaf, leafKey),
	} {
		if p, err := NewWithCA("sb1", nil, s); err == nil || p != nil {
			t.Errorf("%s: accepted", name)
		} else if bytes.Contains([]byte(err.Error()), keyBlock.Bytes[:8]) {
			t.Errorf("%s: the error shows the key", name)
		}
	}
}

func TestCheckAccessHostLongNames(t *testing.T) {
	for _, in := range []string{
		strings.Repeat("a", 300),
		strings.Repeat("a.", 127) + "co", // 256 with every label short enough
	} {
		if got, err := CheckAccessHost(in); err == nil || !strings.Contains(err.Error(), "253") {
			t.Errorf("a name of %d bytes: %q, %v", len(in), got, err)
		}
	}
}

// The address of the node is recognized whatever else the list holds, and an
// address that can't be read counts as the node's.
func TestHasAddr(t *testing.T) {
	own := []net.Addr{
		&net.UnixAddr{Name: "/x", Net: "unix"},
		&net.IPNet{IP: net.IPv4(192, 0, 2, 7), Mask: net.CIDRMask(24, 32)},
	}
	for ip, want := range map[string]bool{"192.0.2.7": true, "::ffff:192.0.2.7": true, "192.0.2.8": false} {
		if got := hasAddr(own, net.ParseIP(ip)); got != want {
			t.Errorf("hasAddr(%s) = %v", ip, got)
		}
	}
	if !hasAddr(own, net.IP{1, 2}) {
		t.Error("an address of two bytes was let through")
	}
}

// One direction of a limited connection ends, the other goes on.
func TestLimitedConnectionEndsOneDirection(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := LimitListener(inner, 1)
	defer ln.Close()
	client, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	server.SetDeadline(time.Now().Add(5 * time.Second))
	if err := server.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read %d, %v; want the end", n, err)
	}
	if _, err := client.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(server, make([]byte, 1)); err != nil {
		t.Errorf("the other direction ended too: %v", err)
	}
	// A connection that can't end one direction ends whole.
	a, b := net.Pipe()
	defer b.Close()
	if err := (&limitConn{Conn: a, release: func() {}}).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("err = %v, want the end", err)
	}
}

// A failed Accept gives its place back.
func TestLimitListenerKeepsItsPlacesOnErrors(t *testing.T) {
	broken := errors.New("too many open files")
	ln := LimitListener(errListener{broken}, 1)
	for range 3 {
		done := make(chan error, 1)
		go func() { _, err := ln.Accept(); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, broken) {
				t.Fatalf("err = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Accept waits for a place that nobody holds")
		}
	}
}

type errListener struct{ err error }

func (l errListener) Accept() (net.Conn, error) { return nil, l.err }
func (l errListener) Close() error              { return nil }
func (l errListener) Addr() net.Addr            { return &net.TCPAddr{} }

// The audit trail names the default port of a plain request too.
func TestInjectionOverHTTPIsLoggedWithItsPort(t *testing.T) {
	log := &lockedBuffer{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }))
	defer up.Close()
	c := proto.Credential{Domain: "api.test", Header: "X-Key", Value: canary, AllowHTTP: true}
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"api.test"}, BlockPrivate: allowPrivate, Credentials: []proto.Credential{c}})
	p.Logger = slog.New(slog.NewTextHandler(log, nil))
	p.connect = func(ctx context.Context, d *net.Dialer, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, up.Listener.Addr().String())
	}
	resp, err := proxyClient(t, p).Get((&url.URL{Scheme: "http", Host: "api.test", Path: "/x"}).String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if s := log.String(); !strings.Contains(s, "port=80") || strings.Contains(s, canary) {
		t.Errorf("log: %s", s)
	}
	// Without a logger the request goes out all the same.
	p.Logger = nil
	resp, err = proxyClient(t, p).Get("http://api.test/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status %d", resp.StatusCode)
	}
}

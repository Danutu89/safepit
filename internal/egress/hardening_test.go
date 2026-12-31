package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestIsPrivate(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "0.0.0.0", "224.0.0.1",
		"0.1.2.3", "100.64.0.1", "100.100.100.200", "192.0.0.192", "198.18.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "fe80::1", "fd00:ec2::254", "ff02::1", "fec0::1",
		"::ffff:169.254.169.254", "::127.0.0.1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::a00:1", "2002:a00:1::1",
	} {
		if !isPrivate(net.ParseIP(s)) {
			t.Errorf("%s passes as public", s)
		}
	}
	for _, s := range []string{
		"1.1.1.1", "100.63.255.255", "100.128.0.1", "192.0.1.1", "198.20.0.1", "223.255.255.255",
		"2606:4700::1111", "::ffff:1.1.1.1", "64:ff9b::101:101", "2002:101:101::1",
	} {
		if isPrivate(net.ParseIP(s)) {
			t.Errorf("%s is refused", s)
		}
	}
}

// connect opens a CONNECT tunnel to addr through the proxy at proxyAddr.
func connect(t *testing.T, proxyAddr, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", addr, addr)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("CONNECT = %d", resp.StatusCode)
	}
	return c, br
}

// echoServer accepts connections, echoes, and never closes first. closed
// counts the connections that ended.
func echoServer(t *testing.T) (addr string, closed *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	closed = &atomic.Int64{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(c, c)
				closed.Add(1)
			}()
		}
	}()
	return ln.Addr().String(), closed
}

func tunnelEnds(c net.Conn, br *bufio.Reader) bool {
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := br.ReadByte()
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

func TestTunnelsEndWithThePolicyAndTheProxy(t *testing.T) {
	addr, _ := echoServer(t)
	for name, stop := range map[string]func(p *Proxy){
		"host no longer allowed": func(p *Proxy) { p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"api.github.com"}}) },
		"private blocked": func(p *Proxy) {
			p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: blockPrivate})
		},
		"proxy closed": func(p *Proxy) { p.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
			ps := httptest.NewServer(p)
			defer ps.Close()
			c, br := connect(t, ps.Listener.Addr().String(), addr)
			stop(p)
			if !tunnelEnds(c, br) {
				t.Fatal("the tunnel is still open")
			}
		})
	}
}

func TestTunnelSurvivesAnUnrelatedPolicyChange(t *testing.T) {
	addr, _ := echoServer(t)
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
	ps := httptest.NewServer(p)
	defer ps.Close()
	c, br := connect(t, ps.Listener.Addr().String(), addr)
	p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"127.0.0.1", "api.github.com"}, BlockPrivate: allowPrivate})
	io.WriteString(c, "x")
	if b, err := br.ReadByte(); err != nil || b != 'x' {
		t.Fatalf("echo = %q, %v", b, err)
	}
}

// A keep-alive connection opened before block_private must not be reused.
func TestBlockPrivateAppliesToPooledConnections(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
	c := proxyClient(t, p)
	get := func() int {
		resp, err := c.Get(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := get(); got != 200 {
		t.Fatalf("before = %d", got)
	}
	p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: blockPrivate})
	if got := get(); got != http.StatusForbidden {
		t.Fatalf("after block_private = %d, want 403", got)
	}
}

func TestTraceIsRefused(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Write(w) // what a server that supports TRACE does
	}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate,
		Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "host-value", AllowHTTP: true}},
	})
	req, _ := http.NewRequest(http.MethodTrace, up.URL, nil)
	resp, err := proxyClient(t, p).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), "host-value") {
		t.Fatal("the injected credential came back to the sandbox")
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
}

func TestLeafCacheIsBounded(t *testing.T) {
	p := New("sb1", nil)
	for i := range 3 * 256 {
		if _, err := p.certFor(fmt.Sprintf("h%d.example.com", i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(p.leaves); n > 256 {
		t.Fatalf("%d certificates kept", n)
	}
	a, _ := p.certFor("api.example.com")
	b, _ := p.certFor("API.example.com.")
	if a != b {
		t.Fatal("the same host has two certificates")
	}
}

// The body reaches the sandbox as the server sent it.
func TestResponseEncodingIsLeftAlone(t *testing.T) {
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Accept-Encoding")
	}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
	c := proxyClient(t, p)
	c.Transport.(*http.Transport).DisableCompression = true
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "" {
		t.Fatalf("the proxy asked for %q by itself", got)
	}
}

// A model's answer can take minutes before its first byte.
func TestSlowAnswersAreNotCut(t *testing.T) {
	if d := New("sb1", nil).tr.ResponseHeaderTimeout; d != 0 && d < 10*time.Minute {
		t.Fatalf("an answer that starts after %v is cut", d)
	}
}

func TestUpgradeHTTPSWithExplicitPort80(t *testing.T) {
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"api.test"}, BlockPrivate: allowPrivate, UpgradeHTTPS: []string{"api.test"}})
	dialed := make(chan string, 1)
	p.tr.DialTLSContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed <- addr
		return nil, errors.New("stop here")
	}
	resp, err := proxyClient(t, p).Get("http://api.test:80/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := <-dialed; got != "api.test:443" {
		t.Fatalf("dialed %s, want api.test:443", got)
	}
}

// "*" in the allowlist, which only the sandbox's owner decides, does not
// open the node's own services or the metadata service.
func TestRefuseHost(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "169.254.169.254", "0.0.0.0", "::1", "::", "fe80::1", "fd00:ec2::254", "100.100.100.200",
		"192.0.0.192", "168.63.129.16", "::ffff:127.0.0.1", "64:ff9b::a9fe:a9fe",
	} {
		if !isHost(net.ParseIP(s)) {
			t.Errorf("%s is not seen as the node's", s)
		}
	}
	for _, s := range []string{"10.0.0.5", "192.168.1.1", "100.64.0.1", "1.1.1.1", "2606:4700::1111"} {
		if isHost(net.ParseIP(s)) {
			t.Errorf("%s is refused", s)
		}
	}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	_, port, _ := net.SplitHostPort(up.Listener.Addr().String())
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: allowPrivate})
	p.RefuseHost = true
	ps := httptest.NewServer(p)
	defer ps.Close()
	for _, host := range []string{"127.0.0.1", "localhost"} {
		resp, err := proxyClient(t, p).Get("http://" + host + ":" + port)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", host, resp.StatusCode)
		}
		c, err := net.Dial("tcp", ps.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "CONNECT %s:%s HTTP/1.1\r\nHost: x\r\n\r\n", host, port)
		resp, err = http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d, want 403", host, resp.StatusCode)
		}
		c.Close()
	}
}

func TestLimitListener(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := LimitListener(inner, 2)
	conns := make(chan net.Conn)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	for range 3 {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	first := <-conns
	defer (<-conns).Close()
	select {
	case <-conns:
		t.Fatal("a third connection was accepted")
	case <-time.After(50 * time.Millisecond):
	}
	first.Close()
	first.Close() // counts once
	third := <-conns
	defer third.Close()
	ln.Close() // Accept is waiting for a free place
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("Accept still waits after Close")
	}
}

// countedListener knows how many of its connections were ever open at once.
type countedListener struct {
	net.Listener
	open, most atomic.Int64
}

func (l *countedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.most.Store(max(l.most.Load(), l.open.Add(1))) // one Accept at a time
	return &countedConn{Conn: c, l: l}, nil
}

type countedConn struct {
	net.Conn
	l    *countedListener
	once sync.Once
}

func (c *countedConn) Close() error {
	defer c.once.Do(func() { c.l.open.Add(-1) })
	return c.Conn.Close()
}

// A program in a sandbox that opens connections to the proxy without end gets as many
// as the limit and no more, however many come at once, and the proxy answers again
// as soon as the first of them close.
func TestLimitListenerUnderAFlood(t *testing.T) {
	const limit, flood = 32, 400
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counted := &countedListener{Listener: inner}
	ln := LimitListener(counted, limit)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }),
	}
	go srv.Serve(ln)
	defer srv.Close()
	// None of them says anything, so the server can only wait for them.
	conns := make(chan net.Conn, flood)
	var dials sync.WaitGroup
	for range 8 {
		dials.Add(1)
		go func() {
			defer dials.Done()
			for range flood / 8 {
				// What is over the backlog of the system may not get through.
				if c, err := net.DialTimeout("tcp", inner.Addr().String(), 200*time.Millisecond); err == nil {
					conns <- c
				}
			}
		}()
	}
	for end := time.Now().Add(5 * time.Second); ln.Open() < limit; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections, want %d", ln.Open(), limit)
		}
	}
	dials.Wait()
	close(conns)
	if len(conns) <= limit {
		t.Fatalf("only %d connections came", len(conns))
	}
	if n := counted.most.Load(); n != limit {
		t.Errorf("%d connections were open at once, want %d", n, limit)
	}
	for c := range conns {
		c.Close()
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	res, err := client.Get("http://" + inner.Addr().String())
	if err != nil {
		t.Fatalf("after the flood: %v", err)
	}
	res.Body.Close()
	if n := counted.most.Load(); n != limit {
		t.Errorf("%d connections were open at once, want %d", n, limit)
	}
}

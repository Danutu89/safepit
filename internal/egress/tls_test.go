package egress

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func certPoolFor(t *testing.T, s *httptest.Server) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	return pool
}

func TestUpgradeHTTPS(t *testing.T) {
	var gotAuth, gotBody string
	var gotTLS bool
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotTLS = r.TLS != nil
		fmt.Fprint(w, "upgraded-ok")
	}))
	defer up.Close()

	p := New("sb1", &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate,
		UpgradeHTTPS: []string{"127.0.0.1"},
		Credentials:  []proto.Credential{{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer upgraded-secret"}},
	})
	p.UpstreamTLS = &tls.Config{RootCAs: certPoolFor(t, up)}
	c := proxyClient(t, p)
	httpURL := "http://" + strings.TrimPrefix(up.URL, "https://") + "/sdk"
	req, _ := http.NewRequest("POST", httpURL, strings.NewReader("req-body"))
	req.Header.Set("Authorization", "Bearer forged")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "upgraded-ok" {
		t.Fatalf("response %d %q", resp.StatusCode, b)
	}
	if !gotTLS {
		t.Fatal("upstream request was not HTTPS")
	}
	if gotAuth != "Bearer upgraded-secret" || gotBody != "req-body" {
		t.Fatalf("upstream saw auth=%q body=%q", gotAuth, gotBody)
	}
	if !waitBytes(t, p, int64(len("upgraded-ok")), int64(len("req-body"))) {
		in, out := p.Bytes()
		t.Fatalf("bytes in=%d out=%d", in, out)
	}
}

// waitBytes waits (bounded) for the proxy counters to reach wantIn/wantOut:
// counters are updated after the proxied Write returns, so a client can see
// the body before the count catches up.
func waitBytes(t *testing.T, p *Proxy, wantIn, wantOut int64) bool {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		in, out := p.Bytes()
		if in == wantIn && out == wantOut {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

func TestInterceptTLS(t *testing.T) {
	var gotAuth, gotHost string
	var gotBody string
	var gotTLS bool
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotHost = r.Host
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotTLS = r.TLS != nil
		fmt.Fprint(w, "intercepted-ok")
	}))
	defer up.Close()

	pol := proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate,
		Credentials:  []proto.Credential{{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer intercepted-secret"}},
		InterceptTLS: true,
	}
	p := New("sb1", &pol)
	p.UpstreamTLS = &tls.Config{RootCAs: certPoolFor(t, up)}

	// The CA is exported as PEM and is a real CA certificate.
	caPEM := p.CACertPEM()
	block, _ := pem.Decode(caPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("CACertPEM is not a PEM certificate: %q", caPEM)
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !caCert.IsCA {
		t.Fatalf("CA cert invalid: %v", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		t.Fatal("failed to trust sandbox CA")
	}

	ps := httptest.NewServer(p)
	defer ps.Close()
	pu, _ := url.Parse(ps.URL)
	hc := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu),
		TLSClientConfig: &tls.Config{RootCAs: caPool},
	}}
	t.Cleanup(func() {
		if tr, ok := hc.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
	req, _ := http.NewRequest("POST", up.URL+"/inner", strings.NewReader("inner-req"))
	req.Header.Set("Authorization", "Bearer forged-by-guest")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "intercepted-ok" {
		t.Fatalf("response %d %q", resp.StatusCode, b)
	}
	if !gotTLS {
		t.Fatal("upstream request was not HTTPS")
	}
	if gotAuth != "Bearer intercepted-secret" {
		t.Fatalf("credential not injected through TLS interception: %q", gotAuth)
	}
	if gotBody != "inner-req" {
		t.Fatalf("upstream body %q", gotBody)
	}
	if !waitBytes(t, p, int64(len("intercepted-ok")), int64(len("inner-req"))) {
		in, out := p.Bytes()
		t.Fatalf("bytes in=%d out=%d", in, out)
	}

	// A different inner Host header is not forwarded: the upstream sees the
	// CONNECT target as Host (no domain-fronting with the target's credentials).
	reqHost, _ := http.NewRequest("GET", up.URL+"/hostcheck", nil)
	reqHost.Host = "evil.example"
	hresp, err := hc.Do(reqHost)
	if err != nil {
		t.Fatal(err)
	}
	hresp.Body.Close()
	if hresp.StatusCode != 200 {
		t.Fatalf("host mismatch request status %d", hresp.StatusCode)
	}
	wantTargetHost := strings.TrimPrefix(up.URL, "https://")
	if gotHost != wantTargetHost {
		t.Fatalf("upstream Host = %q, want CONNECT target %q", gotHost, wantTargetHost)
	}

	// BlockPrivate still applies inside the intercepted request.
	pBlocked := New("sb2", nil)
	pBlocked.SetPolicy(proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"},
		Credentials:  pol.Credentials,
		InterceptTLS: true,
		BlockPrivate: blockPrivate,
	})
	pBlocked.UpstreamTLS = &tls.Config{RootCAs: certPoolFor(t, up)}
	caPool2 := x509.NewCertPool()
	caPool2.AppendCertsFromPEM(pBlocked.CACertPEM())
	ps2 := httptest.NewServer(pBlocked)
	defer ps2.Close()
	pu2, _ := url.Parse(ps2.URL)
	hc2 := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu2),
		TLSClientConfig: &tls.Config{RootCAs: caPool2},
	}}
	t.Cleanup(func() {
		if tr, ok := hc2.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
	resp2, err := hc2.Get(up.URL + "/blocked")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden || resp2.Header.Get(HeaderDenied) != "denied" {
		t.Fatalf("private destination: want 403 denied, got %d %q", resp2.StatusCode, resp2.Header.Get(HeaderDenied))
	}

	// A host without credentials stays a plain CONNECT tunnel: the client
	// sees the upstream's own certificate, not one signed by our CA.
	pPlain := New("sb3", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate, InterceptTLS: true})
	ps3 := httptest.NewServer(pPlain)
	defer ps3.Close()
	pu3, _ := url.Parse(ps3.URL)
	hc3 := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu3),
		TLSClientConfig: &tls.Config{RootCAs: certPoolFor(t, up)},
	}}
	t.Cleanup(func() {
		if tr, ok := hc3.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
	resp3, err := hc3.Get(up.URL + "/plain")
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Fatalf("plain tunnel status %d", resp3.StatusCode)
	}
}

func TestConnectTunnelBytes(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()

	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
	ps := httptest.NewServer(p)
	defer ps.Close()
	u, _ := url.Parse(ps.URL)
	c, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", echoLn.Addr(), echoLn.Addr())
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		t.Fatalf("CONNECT answer %q %v", line, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil || l == "\r\n" {
			break
		}
	}
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo %q %v", buf, err)
	}
	if !waitBytes(t, p, 4, 4) {
		in, out := p.Bytes()
		t.Fatalf("tunnel bytes in=%d out=%d, want 4/4", in, out)
	}
	if a, _ := p.Stats(); a != 1 {
		t.Fatalf("allowed=%d", a)
	}
}

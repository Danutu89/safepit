package egress

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestAllowed(t *testing.T) {
	cases := []struct {
		allow []string
		host  string
		want  bool
	}{
		{[]string{"api.github.com"}, "api.github.com", true},
		{[]string{"api.github.com"}, "API.GitHub.com.", true},
		{[]string{"api.github.com"}, "github.com", false},
		{[]string{"*.github.com"}, "api.github.com", true},
		{[]string{"*.github.com"}, "github.com", true},
		{[]string{"*.github.com"}, "evilgithub.com", false},
		{[]string{"*"}, "anything.example", true},
		{nil, "api.github.com", false},
	}
	for _, c := range cases {
		if got := Allowed(c.allow, c.host); got != c.want {
			t.Errorf("Allowed(%v, %q) = %v, want %v", c.allow, c.host, got, c.want)
		}
	}
}

func proxyClient(t *testing.T, p *Proxy) *http.Client {
	t.Helper()
	ps := httptest.NewServer(p)
	t.Cleanup(ps.Close)
	u, _ := url.Parse(ps.URL)
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // test server cert
	}}
}

func TestHTTPAllowAndInject(t *testing.T) {
	var gotAuth, gotProxyAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		w.Write([]byte("upstream-ok"))
	}))
	defer up.Close()

	p := New("sb1", &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate,
		Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer host-secret", AllowHTTP: true}},
	})
	c := proxyClient(t, p)
	req, _ := http.NewRequest("GET", up.URL+"/x", nil)
	req.Header.Set("Authorization", "Bearer guest-forged")
	req.Header.Set("Proxy-Authorization", "Basic abc")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "upstream-ok" {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	if gotAuth != "Bearer host-secret" {
		t.Fatalf("credential not injected / not overriding: %q", gotAuth)
	}
	if gotProxyAuth != "" {
		t.Fatalf("Proxy-Authorization leaked upstream")
	}
	if a, d := p.Stats(); a != 1 || d != 0 {
		t.Fatalf("stats allowed=%d denied=%d", a, d)
	}
}

func TestHTTPDenied(t *testing.T) {
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"api.github.com"}})
	c := proxyClient(t, p)
	resp, err := c.Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(HeaderDenied) != "denied" {
		t.Fatalf("want 403 denied, got %d", resp.StatusCode)
	}
	if _, d := p.Stats(); d != 1 {
		t.Fatalf("denied counter = %d", d)
	}
}

func TestConnectTunnel(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("tls-ok"))
	}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
	c := proxyClient(t, p)
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "tls-ok" {
		t.Fatalf("got %q", b)
	}

	// Same upstream, policy without it: the CONNECT is refused.
	p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"api.github.com"}})
	c2 := proxyClient(t, p)
	if _, err := c2.Get(up.URL); err == nil {
		t.Fatal("CONNECT to a denied host should fail")
	}
}

func TestBlockPrivate(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: blockPrivate})
	c := proxyClient(t, p)
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("loopback must be blocked with BlockPrivate, got %d", resp.StatusCode)
	}
}

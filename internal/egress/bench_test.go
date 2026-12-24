package egress

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// One HTTPS request of a sandbox through the proxy, on a connection of its own
// and on one that is kept, and what interception adds for each new host: a
// certificate.
func BenchmarkProxy(b *testing.B) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }))
	defer up.Close()
	private := false
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: &private})
	ps := httptest.NewServer(p)
	defer ps.Close()
	proxy, err := url.Parse(ps.URL)
	if err != nil {
		b.Fatal(err)
	}
	for name, fresh := range map[string]bool{"ConnectNew": true, "ConnectKept": false} {
		b.Run(name, func(b *testing.B) {
			c := &http.Client{Transport: &http.Transport{
				Proxy: http.ProxyURL(proxy), DisableKeepAlives: fresh,
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // the test server's certificate
			}}
			defer c.CloseIdleConnections()
			b.ReportAllocs()
			for b.Loop() {
				resp, err := c.Get(up.URL)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					b.Fatal(err)
				}
				resp.Body.Close()
			}
		})
	}
	b.Run("Leaf", func(b *testing.B) {
		ca, err := newSandboxCA("sb1")
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			i++
			if _, err := ca.leafFor(fmt.Sprintf("h%d.test", i)); err != nil {
				b.Fatal(err)
			}
		}
	})
}

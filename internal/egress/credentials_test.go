package egress

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A credential travels only over TLS, unless it says otherwise itself. A
// request that would need it in clear text is refused, not sent without it.
func TestCredentialsNeedHTTPS(t *testing.T) {
	var plainHits int
	var plainKey, tlsKey string
	plain := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		plainHits++
		plainKey = r.Header.Get("X-Key")
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsKey = r.Header.Get("X-Key")
		if r.URL.Path == "/downgrade" {
			http.Redirect(w, r, plain.URL, http.StatusFound)
		}
	}))
	defer secure.Close()
	upgraded := "http" + strings.TrimPrefix(secure.URL, "https")

	key := proto.Credential{Domain: "127.0.0.1", Header: "X-Key", Value: "host-value"}
	keyHTTP, other, elsewhere := key, key, key
	keyHTTP.AllowHTTP = true
	other.Header = "X-Other"
	elsewhere.Domain = "api.test"

	for _, tc := range []struct {
		name     string
		creds    []proto.Credential
		upgrade  bool
		url      string
		want     int
		plainKey string // what the plain server got
		tlsKey   string // what the TLS server got
	}{
		{"http", []proto.Credential{key}, false, plain.URL, 403, "", ""},
		{"http, allowed by the credential", []proto.Credential{keyHTTP}, false, plain.URL, 200, "host-value", ""},
		{"http, one of two allowed", []proto.Credential{keyHTTP, other}, false, plain.URL, 403, "", ""},
		{"http, credential of another host", []proto.Credential{elsewhere}, false, plain.URL, 200, "", ""},
		{"http raised to https", []proto.Credential{key}, true, upgraded, 200, "", "host-value"},
		{"https", []proto.Credential{key}, false, secure.URL, 200, "", "host-value"},
		{"https redirected to http", []proto.Credential{key}, false, secure.URL + "/downgrade", 403, "", "host-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plainHits, plainKey, tlsKey = 0, "", ""
			pol := proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate, Credentials: tc.creds, InterceptTLS: true}
			if tc.upgrade {
				pol.UpgradeHTTPS = []string{"127.0.0.1"}
			}
			p := New("sb1", &pol)
			p.UpstreamTLS = &tls.Config{RootCAs: certPoolFor(t, secure)}
			ps := httptest.NewServer(p)
			defer ps.Close()
			pu, _ := url.Parse(ps.URL)
			ca := x509.NewCertPool()
			ca.AppendCertsFromPEM(p.CACertPEM())
			c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: ca}}}
			resp, err := c.Get(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tc.want || plainKey != tc.plainKey || tlsKey != tc.tlsKey {
				t.Fatalf("status %d, key over http %q, over https %q; want %d, %q, %q", resp.StatusCode, plainKey, tlsKey, tc.want, tc.plainKey, tc.tlsKey)
			}
			if tc.want != http.StatusForbidden {
				return
			}
			if plainHits != 0 {
				t.Error("the request went out without the credential")
			}
			for _, want := range []string{"https", "upgrade_https", "allow_http"} {
				if !strings.Contains(string(body), want) {
					t.Errorf("the refusal %q does not mention %s", body, want)
				}
			}
			if strings.Contains(string(body), "host-value") {
				t.Error("the refusal shows the credential")
			}
		})
	}
}

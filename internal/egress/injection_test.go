package egress

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const canary = "canary-0123456789-value"

// lockedBuffer is a log that handlers write while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// injecting is a proxy that adds creds to the requests for up, the client of a
// sandbox that trusts its CA, and its log. The policy says nothing about
// interception.
func injecting(t *testing.T, up *httptest.Server, creds ...proto.Credential) (*Proxy, *http.Client, *lockedBuffer) {
	t.Helper()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate, Credentials: creds})
	log := &lockedBuffer{}
	p.Logger = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p.UpstreamTLS = &tls.Config{RootCAs: certPoolFor(t, up)}
	ps := httptest.NewServer(p)
	pu, _ := url.Parse(ps.URL)
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(p.CACertPEM())
	tr := &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: ca}, DisableCompression: true}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		p.Close()
		ps.Close()
	})
	return p, &http.Client{Transport: tr, Timeout: 20 * time.Second}, log
}

func bearer(value string) proto.Credential {
	return proto.Credential{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer " + value}
}

// A credential is enough for interception: nobody has to ask for it, and there
// is no tunnel where the request would go out without the credential.
func TestCredentialsTurnInterceptionOn(t *testing.T) {
	var got string
	up := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer up.Close()
	_, c, _ := injecting(t, up, bearer(canary))
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "Bearer "+canary {
		t.Fatalf("the upstream got the credential %v", got != "")
	}
}

func TestNoTunnelToAHostWithCredentials(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the request went out") }))
	defer up.Close()
	p, c, _ := injecting(t, up, bearer(canary))
	p.ca = nil
	resp, err := c.Get(up.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the proxy opened a tunnel it can't add the credential to")
	}
	if _, denied := p.Stats(); denied != 1 {
		t.Fatalf("%d refusals, want 1", denied)
	}
}

// A tunnel from before the credential would go on carrying requests without it.
func TestNewCredentialClosesOpenTunnels(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: allowPrivate})
	defer p.Close()
	ps := httptest.NewServer(p)
	defer ps.Close()
	conn, err := net.Dial("tcp", ps.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	host := up.Listener.Addr().String()
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
	br := bufio.NewReader(conn)
	if resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"}); err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v, %v", resp, err)
	}
	pol := p.Policy()
	pol.Credentials = []proto.Credential{bearer(canary)}
	p.SetPolicy(pol)
	var ne net.Error
	if _, err := br.ReadByte(); err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("the tunnel is still open: %v", err)
	}
}

// Whatever the sandbox brings to authenticate itself stays behind: a key of
// somebody else would turn an allowed host into a way out for data.
func TestSandboxAuthIsStripped(t *testing.T) {
	var got *http.Request
	up := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r }))
	defer up.Close()
	target := up.Listener.Addr().String()

	for _, tc := range []struct {
		name, header, query, want string
	}{
		{"any API", "X-Api-Key", "a=1&api_key=mine&API%5fKEY=mine&access_token=mine&b=%20;&key=page", "a=1&b=%20;&key=page"},
		{"semicolon", "X-Api-Key", "a=1;api_key=mine&b=2", "b=2"},
		{"Google", "X-Goog-Api-Key", "alt=sse&key=mine&k%65y=mine&Key=mine", "alt=sse"},
		{"nothing to strip", "X-Api-Key", "b=2&a=%2F&a", "b=2&a=%2F&a"},
	} {
		for _, scheme := range []string{"intercepted", "absolute"} {
			t.Run(tc.name+"/"+scheme, func(t *testing.T) {
				got = nil
				p, c, _ := injecting(t, up, proto.Credential{Domain: "127.0.0.1", Header: tc.header, Value: canary})
				u := "https://" + target
				if scheme == "absolute" { // the proxy raises it to https
					pol := p.Policy()
					pol.UpgradeHTTPS = []string{"127.0.0.1"}
					p.SetPolicy(pol)
					u = "http://mine:mine@" + target
				}
				req, _ := http.NewRequest("GET", u+"/v1/x?"+tc.query, nil)
				for _, h := range []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "X-Auth-Token", "Private-Token", "Proxy-Authorization"} {
					req.Header.Set(h, "mine")
				}
				req.Header["X_Api_Key"] = []string{"mine"}
				req.Header["x_goog_api_key"] = []string{"mine"}
				req.Header.Set("Anthropic-Version", "2023-06-01")
				req.Header.Set("Range", "bytes=0-3")
				resp, err := c.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if got == nil {
					t.Fatalf("nothing reached the upstream, status %d", resp.StatusCode)
				}
				for h, vs := range got.Header {
					if strings.Contains(strings.Join(vs, " "), "mine") || strings.HasPrefix(vs[0], "Basic ") {
						t.Errorf("%s of the sandbox reached the upstream", h)
					}
				}
				if v := got.Header.Values(tc.header); len(v) != 1 || v[0] != canary {
					t.Errorf("%d values of the injected header", len(v))
				}
				if got.Header.Get("Anthropic-Version") == "" {
					t.Error("an ordinary header was removed")
				}
				if got.Header.Get("Range") != "" {
					t.Error("the sandbox can ask for a piece of an answer, which can't be masked")
				}
				if got.URL.RawQuery != tc.want {
					t.Errorf("query %q, want %q", got.URL.RawQuery, tc.want)
				}
			})
		}
	}

	t.Run("host without credentials", func(t *testing.T) {
		var auth, query string
		plain := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			auth, query = r.Header.Get("X-Api-Key"), r.URL.RawQuery
		}))
		defer plain.Close()
		_, c, _ := injecting(t, up, proto.Credential{Domain: "api.test", Header: "X-Api-Key", Value: canary})
		req, _ := http.NewRequest("GET", plain.URL+"/?api_key=mine", nil)
		req.Header.Set("X-Api-Key", "mine")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if auth != "mine" || query != "api_key=mine" {
			t.Fatalf("the sandbox's own key was changed: %q, %q", auth, query)
		}
	})
}

// A server that repeats what it got doesn't give the value to the sandbox.
func TestEchoedCredentialIsMasked(t *testing.T) {
	const pass = `p"ss/word+&-0123456789`
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("me:"+pass))
	zip := func(s string) string {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		io.WriteString(w, s)
		w.Close()
		return b.String()
	}
	var gotEncoding string
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Accept-Encoding")
		auth := r.Header.Get("Authorization")
		_, token, _ := strings.Cut(auth, " ")
		switch r.URL.Path {
		case "/body":
			fmt.Fprintf(w, "your key %s is wrong, %s", token, token)
		case "/json":
			json.NewEncoder(w).Encode(map[string]string{"auth": auth, "password": pass})
		case "/encoded":
			fmt.Fprint(w, url.QueryEscape(pass), " ", base64.StdEncoding.EncodeToString([]byte(token)))
		case "/header":
			w.Header().Set("X-Echo", auth)
			http.Redirect(w, r, "/?k="+token, http.StatusFound)
		case "/bytes":
			for i := range len(token) {
				io.WriteString(w, token[i:i+1])
				w.(http.Flusher).Flush()
			}
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			io.WriteString(w, zip("key "+token))
		case "/br":
			w.Header().Set("Content-Encoding", "br")
			io.WriteString(w, token)
		case "/malformed":
			c, _, _ := w.(http.Hijacker).Hijack()
			fmt.Fprintf(c, "HTTP/1.1 %s\r\n\r\n", token)
			c.Close()
		}
	}))
	defer up.Close()

	for _, cred := range []proto.Credential{bearer(pass), {Domain: "127.0.0.1", Header: "Authorization", Value: basic}} {
		_, token, _ := strings.Cut(cred.Value, " ")
		stars := strings.Repeat("*", len(token))
		secrets := []string{token, pass, url.QueryEscape(pass), `p\"ss/word`, base64.StdEncoding.EncodeToString([]byte(token))}
		_, c, log := injecting(t, up, cred)
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		for _, tc := range []struct {
			path   string
			status int
			want   string // the body, when it matters
		}{
			{"/body", 200, "your key " + stars + " is wrong, " + stars},
			{"/json", 200, ""},
			{"/encoded", 200, ""},
			{"/header", 302, ""},
			{"/bytes", 200, stars},
			{"/gzip", 200, "key " + stars},
			{"/br", 502, ""},
			{"/malformed", 502, ""},
		} {
			req, _ := http.NewRequest("GET", up.URL+tc.path, nil)
			req.Header.Set("Accept-Encoding", "gzip, br, zstd")
			resp, err := c.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", tc.path, err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("%s: %v", tc.path, err)
			}
			if resp.StatusCode != tc.status || tc.want != "" && string(body) != tc.want {
				t.Errorf("%s: status %d, %d bytes; want %d, %d bytes", tc.path, resp.StatusCode, len(body), tc.status, len(tc.want))
			}
			all := fmt.Sprint(resp.Header, string(body))
			for i, s := range secrets {
				if strings.Contains(all, s) {
					t.Errorf("%s: form %d of the value reached the sandbox", tc.path, i)
				}
			}
			if gotEncoding != "identity" {
				t.Errorf("%s: asked the upstream for %q", tc.path, gotEncoding)
			}
		}
		for i, s := range secrets {
			if strings.Contains(log.String(), s) {
				t.Errorf("form %d of the value is in the log", i)
			}
		}
	}
}

// Each event of a stream arrives when it is sent, not with the next one.
func TestMaskingDoesNotDelayStreams(t *testing.T) {
	next := make(chan struct{})
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		zw := gzip.NewWriter(w)
		var out io.Writer = w
		if r.URL.Path == "/gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			out = zw
		}
		for i := range 3 {
			fmt.Fprintf(out, "data: %d can\n\n", i)
			if out == zw {
				zw.Flush()
			}
			w.(http.Flusher).Flush()
			select {
			case <-next:
			case <-r.Context().Done():
				return
			}
		}
		if out == zw {
			zw.Close()
		}
	}))
	defer up.Close()
	_, c, _ := injecting(t, up, bearer(canary))
	for _, path := range []string{"/", "/gzip"} {
		resp, err := c.Get(up.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(resp.Body)
		for i := range 3 {
			line, err := br.ReadString('\n')
			if want := fmt.Sprintf("data: %d can\n", i); err != nil || line != want {
				t.Fatalf("%s: %q, %v; want %q", path, line, err, want)
			}
			br.ReadString('\n')
			next <- struct{}{}
		}
		resp.Body.Close()
	}
}

// The log says where each credential went, and never its value.
func TestInjectionIsLogged(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	p, c, log := injecting(t, up, bearer(canary))
	resp, err := c.Get(up.URL + "/path-of-the-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	pol := p.Policy()
	pol.Credentials = nil
	p.SetPolicy(pol)
	got := log.String()
	for _, want := range []string{"egress credential injected", "sandbox=sb1", "host=127.0.0.1", "method=GET", "Authorization"} {
		if !strings.Contains(got, want) {
			t.Errorf("the log doesn't have %q", want)
		}
	}
	if strings.Count(got, "injected") != 1 {
		t.Errorf("%d lines for one request", strings.Count(got, "injected"))
	}
	for _, no := range []string{canary, "path-of-the-sandbox"} {
		if strings.Contains(got, no) {
			t.Errorf("the log has %q", no)
		}
	}
}

// The attacks on the binding of a credential to its host: another host, a Host
// header, a name in the request line, a redirect.
func TestCredentialStaysWithItsHost(t *testing.T) {
	var leaked []string
	other := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if strings.Contains(fmt.Sprint(r.Header, r.URL), canary) {
			leaked = append(leaked, r.URL.Path)
		}
	}))
	defer other.Close()
	_, port, _ := net.SplitHostPort(other.Listener.Addr().String())
	elsewhere := "https://localhost:" + port
	var hosts []string
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, elsewhere+"/redirected", http.StatusTemporaryRedirect)
		}
	}))
	defer up.Close()

	p, c, _ := injecting(t, up, bearer(canary))
	pol := p.Policy()
	pol.AllowDomains = []string{"*"}
	p.SetPolicy(pol)
	// localhost has no credential: a plain tunnel, with the server's own certificate.
	c.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true

	for _, tc := range []struct{ url, host string }{
		{elsewhere + "/direct", ""},
		{elsewhere + "/fake-host", "127.0.0.1"},
		{up.URL + "/fake-host", "localhost:" + port},
		{up.URL + "/redirect", ""},
	} {
		req, _ := http.NewRequest("GET", tc.url, nil)
		req.Host = tc.host
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		resp.Body.Close()
	}
	if len(leaked) != 0 {
		t.Errorf("the credential reached another host: %v", leaked)
	}
	for _, h := range hosts {
		if h != up.Listener.Addr().String() {
			t.Errorf("the host of the credential got a request for %q", h)
		}
	}
}

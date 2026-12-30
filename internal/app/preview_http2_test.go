package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/Danutu89/safepit/internal/proto"
)

const h2API, h2Previews = "safepit.example.com", ".safepit.example.com"

// h2Server is a server with TLS whose certificate also fits the previews, as a
// wildcard does: a browser may then use one connection for all of them.
type h2Server struct {
	*App
	pool *x509.CertPool
}

func startH2(t *testing.T) *h2Server {
	cert, key, pool := selfSignedCert(t, t.TempDir(), "api", 1, h2API, "*"+h2Previews)
	return &h2Server{pool: pool, App: startAll(t, Config{
		TLS: TLSModeFiles, TLSCert: cert, TLSKey: key, Domain: "example.com", Listen: "127.0.0.1:0",
	})}
}

// dial opens a TLS connection as a client that asks for host and offers protos.
func (s *h2Server) dial(t *testing.T, host string, protos ...string) (*tls.Conn, error) {
	t.Helper()
	c, err := tls.Dial("tcp", s.Addr(), &tls.Config{RootCAs: s.pool, ServerName: host, NextProtos: protos})
	if err == nil {
		t.Cleanup(func() { c.Close() })
	}
	return c, err
}

// Addr is where the server listens.
func (s *h2Server) Addr() string {
	u, _ := url.Parse(s.URL)
	return u.Host
}

// h2 is one HTTP/2 connection opened for host.
func (s *h2Server) h2(t *testing.T, host string) *http2.ClientConn {
	t.Helper()
	c, err := s.dial(t, host, "h2", "http/1.1")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.ConnectionState().NegotiatedProtocol; p != "h2" {
		t.Fatalf("%s: agreed on %q, want h2", host, p)
	}
	cc, err := new(http2.Transport).NewClientConn(c)
	if err != nil {
		t.Fatal(err)
	}
	return cc
}

// sandbox makes one over HTTP/1.1 and returns its id.
func (s *h2Server) sandbox(t *testing.T, auth string) string {
	t.Helper()
	b, code := s.api(t, "POST", "/v1/sandboxes", `{"preview_auth":"`+auth+`"}`)
	var sb proto.Sandbox
	if code != http.StatusCreated || json.Unmarshal(b, &sb) != nil {
		t.Fatalf("create: %d %s", code, b)
	}
	return sb.ID
}

func (s *h2Server) api(t *testing.T, method, path, body string) ([]byte, int) {
	t.Helper()
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: s.pool},
		DialContext: func(ctx context.Context, nw, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, nw, s.Addr())
		}}}
	req, _ := http.NewRequest(method, "https://"+h2API+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.APIKey)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return b, resp.StatusCode
}

// ask sends one request for host on cc.
func ask(t *testing.T, cc http.RoundTripper, host, path string, header ...string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://"+host+path, nil)
	for i := 0; i < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	resp, err := cc.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s%s: %v", host, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// webApp is an app in a sandbox: with the local runtime, a port of this machine.
func webApp(t *testing.T, h http.HandlerFunc) (port string) {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	_, port, _ = net.SplitHostPort(srv.Listener.Addr().String())
	return port
}

// HTTP/2 is for the previews. The API, with the tunnels of the nodes, keeps
// HTTP/1.1, also for a client that offers h2 first.
func TestHTTP2IsOfferedToPreviewsOnly(t *testing.T) {
	const preview = "3000-sbabc" + h2Previews
	s := startH2(t)
	for _, c := range []struct {
		host, offers, want string
	}{
		{preview, "h2 http/1.1", "h2"},
		{preview, "http/1.1 h2", "h2"},
		{preview, "http/1.1", "http/1.1"},
		{preview, "", ""},
		{strings.ToUpper(preview), "h2", "h2"},
		{h2API, "h2 http/1.1", "http/1.1"},
		{h2API, "http/1.1", "http/1.1"},
		{h2API, "h2", "refused"},
		{"desk" + h2Previews, "h2 http/1.1", "http/1.1"}, // no port: not a preview
		{"0-sbabc" + h2Previews, "h2 http/1.1", "http/1.1"},
	} {
		conn, err := s.dial(t, c.host, strings.Fields(c.offers)...)
		got := "refused"
		if err == nil {
			got = conn.ConnectionState().NegotiatedProtocol
		}
		if got != c.want {
			t.Errorf("%s, offering %q: %q (%v), want %q", c.host, c.offers, got, err, c.want)
		}
	}
	// Without a name, as by IP address.
	conn, err := tls.Dial("tcp", s.Addr(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := conn.ConnectionState().NegotiatedProtocol; p != "http/1.1" {
		t.Errorf("without a name: %q", p)
	}
}

// The challenge of Let's Encrypt comes with a name and one protocol: that has to
// stay in both configs, the one for previews and the one for the rest.
func TestHTTP2LeavesTheACMEChallenge(t *testing.T) {
	base := &tls.Config{NextProtos: []string{"http/1.1", "acme-tls/1"}}
	cfg := previewHTTP2(base, "example.com")
	for host, h2 := range map[string]bool{h2API: false, "3000-sbabc" + h2Previews: true} {
		got, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{ServerName: host, SupportedProtos: []string{"acme-tls/1"}})
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			got = cfg
		}
		if !slices.Contains(got.NextProtos, "acme-tls/1") || slices.Contains(got.NextProtos, "h2") != h2 {
			t.Errorf("%s: %v", host, got.NextProtos)
		}
	}
	if slices.Contains(base.NextProtos, "h2") {
		t.Error("the config of the admin API changed too")
	}
}

// A browser uses one connection for all the names its certificate fits. What a
// request may do depends on the name it asks for, never on the connection.
func TestOneHTTP2ConnectionForSeveralHosts(t *testing.T) {
	s := startH2(t)
	var seen sync.Map // what each app got
	app := func(name string) string {
		return webApp(t, func(w http.ResponseWriter, r *http.Request) {
			seen.Store(name+r.URL.Path, r.Header.Get("Cookie")+"|"+r.Host)
			http.SetCookie(w, &http.Cookie{Name: "app", Value: name})
			fmt.Fprint(w, "app of ", name)
		})
	}
	portA, portB := app("A"), app("B")
	a, b, public := s.sandbox(t, "token"), s.sandbox(t, "token"), s.sandbox(t, "public")
	hostA, hostB := portA+"-"+a+h2Previews, portB+"-"+b+h2Previews
	token := func(id, port string) string {
		body, code := s.api(t, "GET", "/v1/sandboxes/"+id+"/preview/"+port, "")
		var out struct{ URL string }
		_ = json.Unmarshal(body, &out)
		_, tok, ok := strings.Cut(out.URL, "safepit_token=")
		if !ok {
			t.Fatalf("preview url: %d %s", code, body)
		}
		return tok
	}
	tokA, tokB := token(a, portA), token(b, portB)
	cookieA, cookieB := "safepit_preview="+tokA, "safepit_preview="+tokB

	cc := s.h2(t, hostA)
	for _, c := range []struct {
		name, host, path string
		header           []string
		code             int
		body             string
	}{
		{"A without a token", hostA, "/1", nil, 401, "preview token required"},
		{"A with its cookie", hostA, "/2", []string{"Cookie", "x=1; " + cookieA + "; y=2"}, 200, "app of A"},
		{"B without a token", hostB, "/3", nil, 401, "preview token required"},
		{"B with the cookie of A", hostB, "/4", []string{"Cookie", cookieA}, 401, "preview token required"},
		{"B with the token of A", hostB, "/5?safepit_token=" + tokA, nil, 401, "invalid preview token"},
		{"B with its cookie", hostB, "/6", []string{"Cookie", cookieB}, 200, "app of B"},
		{"B from a page of A", hostB, "/7", []string{"Cookie", cookieB, "Origin", "https://" + hostA}, 403, "other sites"},
		{"another port of A with its cookie", portB + "-" + a + h2Previews, "/8", []string{"Cookie", cookieA}, 401, "preview token required"},
		{"a public one", portB + "-" + public + h2Previews, "/9", []string{"Cookie", cookieA}, 200, "app of B"},
		{"SSH", "22-" + public + h2Previews, "/", nil, 400, "port 22"},
		{"a sandbox that isn't there", portA + "-sbnothere" + h2Previews, "/", nil, 404, "sandbox not found"},
		{"the API with a key", h2API, "/v1/me", []string{"Authorization", "Bearer " + s.APIKey}, 421, "only for previews"},
		{"the API with a cookie", h2API, "/v1/sandboxes", []string{"Cookie", cookieA}, 421, "only for previews"},
		{"the tunnel of a node", h2API, "/internal/v1/nodes/x/tunnel", nil, 421, "only for previews"},
		{"a name that isn't ours", "evil.example", "/", nil, 421, "only for previews"},
		{"A again", hostA, "/10", []string{"Cookie", cookieA}, 200, "app of A"},
	} {
		code, body, header := ask(t, cc, c.host, c.path, c.header...)
		if code != c.code || !strings.Contains(body, c.body) {
			t.Errorf("%s: %d %s, want %d and %q", c.name, code, body, c.code, c.body)
		}
		if ck := header.Values("Set-Cookie"); code != 200 && len(ck) > 0 {
			t.Errorf("%s: sets the cookies %q", c.name, ck)
		}
	}
	// Nobody got in, and no app saw the token.
	want := map[string]string{"A/2": "x=1; y=2|" + hostA, "B/6": "|" + hostB, "B/9": cookieA + "|" + portB + "-" + public + h2Previews, "A/10": "|" + hostA}
	seen.Range(func(k, v any) bool {
		if want[k.(string)] != v {
			t.Errorf("an app got %s with %q, want %q", k, v, want[k.(string)])
		}
		delete(want, k.(string))
		return true
	})
	if len(want) > 0 {
		t.Errorf("no app got %v", want)
	}

	// The first visit: the cookie goes to the host that was asked for.
	code, _, header := ask(t, cc, hostB, "/p?q=1&safepit_token="+tokB)
	ck := header.Get("Set-Cookie")
	if code != http.StatusFound || header.Get("Location") != "/p?q=1" || !strings.Contains(ck, tokB) || !strings.Contains(ck, "Secure") || strings.Contains(strings.ToLower(ck), "domain") {
		t.Errorf("token redirect: %d, Location %q, cookie %q", code, header.Get("Location"), ck)
	}
}

// The two names of a request over HTTP/2 can differ. The one that decides who
// may come in is also the one that the app sees.
func TestHTTP2AuthorityWinsOverHost(t *testing.T) {
	s := startH2(t)
	port := webApp(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "host=%s %q", r.Host, r.Header["Host"]) })
	open, closed := port+"-"+s.sandbox(t, "public")+h2Previews, port+"-"+s.sandbox(t, "token")+h2Previews
	for authority, want := range map[string]string{open: "200 host=" + open + " []", closed: "401 "} {
		other := map[string]string{open: closed, closed: open}[authority]
		if got := rawH2(t, s, open, [][2]string{{":method", "GET"}, {":scheme", "https"}, {":authority", authority}, {":path", "/"}, {"host", other}}); !strings.HasPrefix(got, want) {
			t.Errorf("authority %s and host %s: %s", authority, other, got)
		}
	}
}

// rawH2 sends header fields that a proper client wouldn't, and returns the
// status and the body, or how the stream ended.
func rawH2(t *testing.T, s *h2Server, host string, fields [][2]string) string {
	t.Helper()
	c, err := s.dial(t, host, "h2")
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	io.WriteString(c, http2.ClientPreface)
	fr := http2.NewFramer(c, c)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	fr.WriteSettings()
	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	for _, f := range fields {
		enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
	}
	if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: buf.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		t.Fatal(err)
	}
	out := ""
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			return out + " " + err.Error()
		}
		switch f := f.(type) {
		case *http2.MetaHeadersFrame:
			out += f.PseudoValue("status") + " "
		case *http2.DataFrame:
			out += string(f.Data())
		case *http2.RSTStreamFrame:
			return out + "reset " + f.ErrCode.String()
		case *http2.SettingsFrame:
			if v, ok := f.Value(http2.SettingEnableConnectProtocol); ok && v != 0 {
				t.Error("the server says that it takes WebSockets over HTTP/2")
			}
			if v, ok := f.Value(http2.SettingMaxConcurrentStreams); !f.IsAck() && (!ok || v != 100) {
				t.Errorf("%d streams at a time, want 100", v)
			}
		}
		if f.Header().Flags.Has(http2.FlagDataEndStream) && f.Header().StreamID == 1 {
			return out
		}
	}
}

// Hot reload of a dev server: the page comes over HTTP/2 and its WebSocket over
// a connection of its own, which offers HTTP/1.1 alone, as browsers do.
func TestWebSocketOfAPreviewWithHTTP2(t *testing.T) {
	s := startH2(t)
	port := webApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			fmt.Fprint(w, "page")
			return
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		rw.Flush()
		io.Copy(c, rw) // an echo
	})
	host := port + "-" + s.sandbox(t, "public") + h2Previews
	if code, body, _ := ask(t, s.h2(t, host), host, "/"); code != 200 || body != "page" {
		t.Fatalf("the page: %d %s", code, body)
	}
	c, err := s.dial(t, host, "http/1.1")
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET /hmr HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n\r\n", host)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WebSocket: %v, %v", resp, err)
	}
	io.WriteString(c, "ping")
	got := make([]byte, 4)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "ping" {
		t.Errorf("through the WebSocket: %q, %v", got, err)
	}

	// Who tries it over HTTP/2 hears why not, or that the protocol has no such thing.
	common := [][2]string{{":scheme", "https"}, {":authority", host}, {":path", "/hmr"}, {"sec-websocket-version", "13"}}
	if got := rawH2(t, s, host, append([][2]string{{":method", "GET"}}, append(slices.Clone(common), [2]string{"connection", "Upgrade"}, [2]string{"upgrade", "websocket"})...)); !strings.HasPrefix(got, "400 ") || !strings.Contains(got, "not valid in HTTP/2") {
		t.Errorf("an Upgrade over HTTP/2: %q", got)
	}
	if got := rawH2(t, s, host, append([][2]string{{":method", "CONNECT"}, {":protocol", "websocket"}}, common...)); got != "reset PROTOCOL_ERROR" {
		t.Errorf("an extended CONNECT: %q", got)
	}
}

// An app gets six requests of a browser at a time, as over HTTP/1.1, and all the
// requests of other clients at once.
func TestAPageOverHTTP2ComesInTurns(t *testing.T) {
	s := startH2(t)
	var now, most, all atomic.Int64
	release := make(chan struct{})
	port := webApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(proto.HeaderPreviewBrowser) != "" {
			t.Error("the app got the header between gateway and node")
		}
		all.Add(1)
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		if r.URL.Path == "/wait" {
			<-release
			return
		}
		if r.URL.Path == "/stream" {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		time.Sleep(5 * time.Millisecond)
	})
	host := port + "-" + s.sandbox(t, "public") + h2Previews
	load := func(cc http.RoundTripper, n int, path string, header ...string) *sync.WaitGroup {
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://"+host+path, nil)
				for i := 0; i < len(header); i += 2 {
					req.Header.Add(header[i], header[i+1])
				}
				resp, err := cc.RoundTrip(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Error(resp.Status)
				}
			}()
		}
		return &wg
	}
	load(s.h2(t, host), 100, "/", "Sec-Fetch-Mode", "cors").Wait()
	if n := most.Load(); n > 6 {
		t.Errorf("%d requests of a browser at once, want at most 6", n)
	}
	// Long polls: six arrive, and who waits behind them holds up neither the rest
	// of the sandbox nor, for longer than a second, the page.
	reach := func(n int64) time.Duration {
		start := time.Now()
		for all.Load() < n && time.Since(start) < 20*time.Second {
			time.Sleep(time.Millisecond)
		}
		return time.Since(start)
	}
	all.Store(0)
	polls := load(s.h2(t, host), 30, "/wait", "Sec-Fetch-Mode", "cors")
	reach(6)
	began := time.Now()
	id, _, _ := strings.Cut(strings.TrimPrefix(host, port+"-"), ".")
	if b, code := s.api(t, "POST", "/v1/sandboxes/"+id+"/exec", `{"shell":"true"}`); code != 200 {
		t.Errorf("exec: %d %s", code, b)
	}
	if took := time.Since(began); took > 900*time.Millisecond {
		t.Errorf("a command waited %v for the page", took)
	}
	if took := reach(30); all.Load() < 30 || took > 2500*time.Millisecond {
		t.Errorf("%d of 30 long polls after %v more", all.Load(), took)
	}
	for range 30 {
		release <- struct{}{}
	}
	polls.Wait()
	// A stream has begun once its header is there: the next one needs no end of it.
	cc, start := s.h2(t, host), time.Now()
	for range 13 {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://"+host+"/stream", nil)
		req.Header.Set("Sec-Fetch-Mode", "cors")
		resp, err := cc.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
	}
	if took := time.Since(start); took > 900*time.Millisecond {
		t.Errorf("13 streams began after %v", took)
	}
	// Each for itself: all 30 have to be there before one is answered.
	for name, header := range map[string][]string{"a program": {proto.HeaderPreviewBrowser, "mine"}, "a proxy": {"Sec-Fetch-Mode", "cors", "X-Forwarded-For", "192.0.2.1"}} {
		all.Store(0)
		wg := load(s.h2(t, host), 30, "/wait", header...)
		reach(1)
		if took := reach(30); all.Load() < 30 || took > 900*time.Millisecond {
			t.Errorf("%s: %d of 30 requests in %v", name, all.Load(), took)
		}
		for range 30 {
			release <- struct{}{}
		}
		wg.Wait()
	}
}

// Events arrive as they are sent, and an app that dies is no end of the answer.
func TestStreamsOfAPreviewOverHTTP2(t *testing.T) {
	s := startH2(t)
	next := make(chan string)
	port := webApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for m := range next {
			fmt.Fprintf(w, "data: %s\n\n", m)
			w.(http.Flusher).Flush()
			if m == "last" {
				panic(http.ErrAbortHandler)
			}
		}
	})
	host := port + "-" + s.sandbox(t, "public") + h2Previews
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://"+host+"/", nil)
	go func() { next <- "0" }()
	resp, err := s.h2(t, host).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	for i, m := range []string{"0", "1", "2", "last"} {
		if i > 0 {
			next <- m // only after the one before arrived
		}
		if l, err := br.ReadString('\n'); err != nil || l != "data: "+m+"\n" {
			t.Fatalf("event %s: %q, %v", m, l, err)
		}
		br.ReadString('\n')
	}
	if _, err := br.ReadByte(); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("the app died, and the client reads %v", err)
	}
}

// Bodies pass whole in both directions, larger than any window of HTTP/2.
func TestUploadToAPreviewOverHTTP2(t *testing.T) {
	s := startH2(t)
	port := webApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Length", strconv.FormatInt(r.ContentLength, 10))
		io.Copy(w, r.Body)
	})
	host := port + "-" + s.sandbox(t, "public") + h2Previews
	sent := bytes.Repeat([]byte("0123456789abcdef"), 5<<16)
	req, _ := http.NewRequestWithContext(t.Context(), "POST", "https://"+host+"/", bytes.NewReader(sent))
	resp, err := s.h2(t, host).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got, err := io.ReadAll(resp.Body); err != nil || !bytes.Equal(got, sent) || resp.Header.Get("X-Length") != strconv.Itoa(len(sent)) {
		t.Errorf("%d bytes back of %d, length %s, %v", len(got), len(sent), resp.Header.Get("X-Length"), err)
	}
}

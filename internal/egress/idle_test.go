package egress

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// waves is an HTTPS server that every *.test name leads to, behind a proxy. It
// answers when as many requests as a wave has are there, so that each of them
// has a connection of its own.
type waves struct {
	p      *Proxy
	client *http.Client

	dialed atomic.Int64 // connections made by the proxy
	open   atomic.Int64 // and those that are still open

	mu      sync.Mutex
	size    int
	arrived int
	full    chan struct{}
}

func newWaves(t *testing.T, pol proto.EgressPolicy, serve http.HandlerFunc) *waves {
	t.Helper()
	ws := &waves{size: 1, full: make(chan struct{})}
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws.mu.Lock()
		full := ws.full
		if ws.arrived++; ws.arrived == ws.size {
			ws.arrived, ws.full = 0, make(chan struct{})
			close(full)
		}
		ws.mu.Unlock()
		select {
		case <-full:
		case <-r.Context().Done():
		}
		if serve != nil {
			serve(w, r)
		}
		io.WriteString(w, "ok")
	}))
	up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			ws.dialed.Add(1)
			ws.open.Add(1)
		case http.StateClosed:
			ws.open.Add(-1)
		}
	}
	up.StartTLS()
	t.Cleanup(up.Close)

	ws.p = New("sb1", &pol)
	ws.p.Logger = nil
	ws.p.UpstreamTLS = &tls.Config{InsecureSkipVerify: true}
	ws.p.connect = func(ctx context.Context, d *net.Dialer, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, up.Listener.Addr().String())
	}
	t.Cleanup(ws.p.Close)
	ps := httptest.NewServer(ws.p)
	t.Cleanup(ps.Close)
	proxy, err := url.Parse(ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{Proxy: http.ProxyURL(proxy), MaxIdleConnsPerHost: 100}
	t.Cleanup(tr.CloseIdleConnections)
	ws.client = &http.Client{Transport: tr, Timeout: 20 * time.Second}
	return ws
}

// send makes a wave of n requests, the i-th to host(i).
func (ws *waves) send(t *testing.T, n int, host func(i int) string) {
	t.Helper()
	ws.mu.Lock()
	ws.size = n
	ws.mu.Unlock()
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := ws.client.Get("http://" + host(i) + "/")
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "ok" {
				t.Errorf("%s: %q, %v", host(i), b, err)
			}
		}()
	}
	wg.Wait()
}

func (ws *waves) waitOpen(t *testing.T, what string, ok func(open int64) bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(ws.open.Load()); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: %d connections open", what, ws.open.Load())
		}
	}
}

func onHost(host string) func(int) string { return func(int) string { return host } }

func upgraded(hosts ...string) proto.EgressPolicy {
	return proto.EgressPolicy{AllowDomains: hosts, UpgradeHTTPS: hosts, BlockPrivate: allowPrivate}
}

// Requests that a sandbox makes at once, again and again, go over the
// connections of the first ones: each new one costs a TCP and a TLS handshake.
func TestParallelRequestsReuseConnections(t *testing.T) {
	const callers, rounds = 10, 10
	ws := newWaves(t, upgraded("api.test"), nil)
	for range rounds {
		ws.send(t, callers, onHost("api.test"))
	}
	// A connection is free again just after its answer ends, so a wave may
	// find a few that are not yet.
	if n := ws.dialed.Load(); n > 2*callers {
		t.Errorf("%d connections for %d waves of %d requests, at most %d expected", n, rounds, callers, 2*callers)
	}
}

// What stays open after a burst is bounded: it is memory and descriptors of the
// node, for every sandbox.
func TestIdleConnectionsAreBounded(t *testing.T) {
	ws := newWaves(t, upgraded("api.test"), nil)
	ws.send(t, 60, onHost("api.test"))
	ws.waitOpen(t, "after a burst", func(n int64) bool { return n <= idlePerHost })
}

// Idle connections don't outlive the policy that allowed them, and nothing goes
// over them afterwards.
func TestIdleConnectionsEndWithThePolicy(t *testing.T) {
	for name, pol := range map[string]proto.EgressPolicy{
		"host no longer allowed": {AllowDomains: []string{"other.test"}, BlockPrivate: allowPrivate},
		"private blocked":        {AllowDomains: []string{"api.test"}, UpgradeHTTPS: []string{"api.test"}, BlockPrivate: blockPrivate},
	} {
		t.Run(name, func(t *testing.T) {
			ws := newWaves(t, upgraded("api.test"), nil)
			ws.send(t, 10, onHost("api.test"))
			ws.waitOpen(t, "before", func(n int64) bool { return n > 2 })
			ws.p.SetPolicy(pol)
			ws.waitOpen(t, "after the change", func(n int64) bool { return n == 0 })
			before := ws.dialed.Load()
			resp, err := ws.client.Get("http://api.test/")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || ws.dialed.Load() != before {
				t.Errorf("a request after the change: %s, %d new connections", resp.Status, ws.dialed.Load()-before)
			}
		})
	}
}

// Hosts may share an address. A connection made for one never carries a request
// to another, nor its credential.
func TestConnectionsAreOfOneHost(t *testing.T) {
	policy := func(round int) proto.EgressPolicy {
		pol := upgraded("a.test", "b.test", "c.test")
		pol.Credentials = []proto.Credential{
			{Domain: "a.test", Header: "X-Key", Value: fmt.Sprint("secret-a-", round)},
			{Domain: "b.test", Header: "X-Key", Value: fmt.Sprint("secret-b-", round)},
		}
		return pol
	}
	var round atomic.Int64
	ws := newWaves(t, policy(0), func(_ http.ResponseWriter, r *http.Request) {
		want := map[string]string{"a.test": fmt.Sprint("secret-a-", round.Load()), "b.test": fmt.Sprint("secret-b-", round.Load())}[r.Host]
		if got := r.Header.Get("X-Key"); got != want {
			t.Errorf("%s got the credential %q, want %q", r.Host, got, want)
		}
		// The name in the handshake is that of the first request.
		if r.TLS.ServerName != r.Host {
			t.Errorf("a request to %s over a connection to %s", r.Host, r.TLS.ServerName)
		}
	})
	for i := range 6 {
		if i%2 == 0 {
			round.Store(int64(i))
			ws.p.SetPolicy(policy(i))
		}
		ws.send(t, 30, func(j int) string { return []string{"a.test", "b.test", "c.test"}[(i+j)%3] })
	}
}

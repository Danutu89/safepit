package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

const netSecret = "e2e-cluster-secret-0123456789abcdef0123456789"

// relayWire is the network between two replicas: a TCP forwarder in front of
// one's relay that keeps what it saw, and that a test can cut, freeze or point
// at somebody else.
type relayWire struct {
	ln     net.Listener
	mu     sync.Mutex
	target string
	conns  []net.Conn
	seen   bytes.Buffer
	frozen atomic.Bool
}

func newRelayWire(t *testing.T) *relayWire {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &relayWire{ln: ln}
	go w.serve()
	t.Cleanup(w.cut)
	return w
}

func (w *relayWire) addr() string { return w.ln.Addr().String() }

func (w *relayWire) serve() {
	for {
		c, err := w.ln.Accept()
		if err != nil {
			return
		}
		w.mu.Lock()
		target := w.target
		w.conns = append(w.conns, c)
		w.mu.Unlock()
		if w.frozen.Load() {
			continue // never answered
		}
		go func() {
			d, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				return
			}
			w.mu.Lock()
			w.conns = append(w.conns, d)
			w.mu.Unlock()
			go w.copy(d, c)
			w.copy(c, d)
		}()
	}
}

func (w *relayWire) copy(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if w.frozen.Load() {
			return // neither side hears of the other again
		}
		w.mu.Lock()
		w.seen.Write(buf[:n])
		w.mu.Unlock()
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				src.Close()
				return
			}
		}
		if err != nil {
			dst.Close()
			return
		}
	}
}

// freeze is a host that disappears: connections stay open and say nothing.
func (w *relayWire) freeze() { w.frozen.Store(true) }

// cut is a process that dies: its connections close and nobody listens.
func (w *relayWire) cut() {
	w.ln.Close()
	w.dropConns()
}

func (w *relayWire) dropConns() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.conns {
		c.Close()
	}
	w.conns = nil
}

// redirect sends the connections made from now on to addr.
func (w *relayWire) redirect(addr string) {
	w.mu.Lock()
	w.target = addr
	w.mu.Unlock()
	w.dropConns()
}

func (w *relayWire) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.seen.Bytes())
}

// networkReplicas returns what starts replicas with a data directory of their
// own and a relay on the network; the first is reached through wire. With
// SAFEPIT_TEST_POSTGRES_DSN they are whole processes' worth of app.Start on
// Postgres. Otherwise they are bare gateways on one SQLite file: app.Start
// refuses SQLite for a network relay, but the relay doesn't care.
func networkReplicas(t *testing.T, dir string, wire *relayWire) func() *app.App {
	dsn := postgresSchema(t)
	started := 0
	return func() *app.App {
		started++
		own := filepath.Join(dir, fmt.Sprintf("host%d", started))
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listen, advertise := ln.Addr().String(), ln.Addr().String()
		if started == 1 {
			wire.redirect(listen)
			advertise = wire.addr()
		}
		if dsn == "" {
			return bareReplica(t, filepath.Join(dir, "shared.db"), netSecret, func(c *gateway.Config) {
				c.RelayListener, c.RelayAdvertise = ln, advertise
			})
		}
		ln.Close() // app.Start listens there itself
		if err := os.MkdirAll(own, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(own, "cluster-secret"), []byte(netSecret), 0o600); err != nil {
			t.Fatal(err)
		}
		a, err := app.Start(context.Background(), app.Config{
			Role: "gateway", Listen: "127.0.0.1:0", DataDir: own, Store: dsn, PreviewSecret: "preview",
			Domain: "safepit-test.local", HA: true, ReaperInterval: 30 * time.Millisecond,
			RelayListen: listen, RelayAdvertise: advertise,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
}

// bareReplica is a gateway without the rest of a process.
func bareReplica(t *testing.T, db, secret string, mod func(*gateway.Config)) *app.App {
	t.Helper()
	st, err := store.OpenSQLite(db)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(nil)
	cfg := gateway.Config{
		Store: st, Domain: "safepit-test.local", PublicURL: "http://" + srv.Listener.Addr().String(),
		JoinToken: "spj_e2e", PreviewSecret: "preview", PolicyKey: secret, ClusterSecret: secret,
		HA: true, ReaperInterval: 30 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	mod(&cfg)
	gw, err := gateway.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = gw.Handler()
	srv.Start()
	a := &app.App{URL: srv.URL, JoinToken: cfg.JoinToken, Gateway: gw, Store: st}
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); a.Close() })
	return a
}

// postgresSchema is an empty schema of the test Postgres, or "" without one.
func postgresSchema(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SAFEPIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		return ""
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("SAFEPIT_TEST_POSTGRES_DSN must be a postgres:// URL: %v", err)
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("spe2e_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// Everything that works through the Unix socket works between replicas that
// share only the database, and the wire between them shows none of it.
func TestHANetworkRelay(t *testing.T) {
	env := startHA(t, haOpts{network: true})
	testGatewayRelay(t, env)
	id := createSandbox(t, env.apiB)
	ptyRoundTrip(t, env.apiB, id)
	tunnelRoundTrip(t, env.apiB, id, hashServer(t))

	seen := env.wire.bytes()
	if len(seen) < 3<<20 {
		t.Fatalf("only %d bytes between the replicas", len(seen))
	}
	for _, s := range []string{netSecret, "Cluster-Secret", "via relay", "HTTP/1.1", "/internal/v1/"} {
		if bytes.Contains(seen, []byte(s)) {
			t.Errorf("%q is readable between the replicas", s)
		}
	}
}

func TestHANetworkFailover(t *testing.T) {
	testFailoverAndReaper(t, haOpts{network: true})
}

// Nobody else gets anything from a relay on the network, nor from its paths on
// the public API.
func TestHANetworkRelayStrangers(t *testing.T) {
	env := startHA(t, haOpts{network: true})
	const path = "/relay/node1/internal/v1/info"
	for name, tr := range map[string]*http.Transport{
		"no TLS":         {},
		"no certificate": {TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		"own certificate": {TLSClientConfig: &tls.Config{InsecureSkipVerify: true,
			Certificates: []tls.Certificate{ownCert(t, "r1.relay.safepit.internal")}}},
	} {
		scheme := "https://"
		if tr.TLSClientConfig == nil {
			scheme = "http://"
		}
		tr.DisableKeepAlives = true
		req, _ := http.NewRequest("GET", scheme+env.wire.addr()+path, nil)
		req.Header.Set("X-Safepit-Cluster-Secret", netSecret)
		resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest { // net/http, to HTTP on a TLS port
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	for _, p := range []string{path, "/ping"} {
		if code, body := env.apiA.doBody("GET", p, nil); code != http.StatusNotFound {
			t.Errorf("%s on the public API: %d %s", p, code, body)
		}
	}
}

func ownCert(t *testing.T, name string) tls.Certificate {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// wantNoRelay: replica B says that it can't reach the node.
func wantNoRelay(t *testing.T, env *haEnv, id, why string) {
	t.Helper()
	code, body := env.apiB.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: "echo no"})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "not connected") {
		t.Errorf("%s: exec through B: %d %s, want 503", why, code, body)
	}
}

// Somebody else at the address of a replica gets no request, whether it is a
// stranger with a certificate in the replica's name or another replica.
func TestHANetworkRelayReplacedCertificate(t *testing.T) {
	env := startHA(t, haOpts{network: true})
	id := createSandbox(t, env.apiB)

	var asked atomic.Int32
	thief := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	thief.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	thief.TLS = &tls.Config{Certificates: []tls.Certificate{ownCert(t, env.a.Gateway.ReplicaID()+".relay.safepit.internal")}}
	thief.StartTLS()
	defer thief.Close()

	real := env.wire.target
	env.wire.redirect(thief.Listener.Addr().String())
	wantNoRelay(t, env, id, "a stranger's certificate")
	if n := asked.Load(); n != 0 {
		t.Errorf("the stranger got %d requests", n)
	}
	list, err := env.b.Store.(store.ReplicaStore).ListReplicas(t.Context(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if r.ID == env.b.Gateway.ReplicaID() {
			env.wire.redirect(strings.TrimPrefix(r.InternalAddr, "tls://"))
			wantNoRelay(t, env, id, "another replica")
		}
	}
	env.wire.redirect(real)
	if res, err := env.apiB.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "echo back"}); err != nil || res.Stdout != "back\n" {
		t.Fatalf("exec once the replica is back at its address: %+v %v", res, err)
	}
}

// A replica with another secret serves what it can, and never reaches the
// tunnels of the others.
func TestHANetworkRelayWrongSecret(t *testing.T) {
	t.Setenv("SAFEPIT_TEST_POSTGRES_DSN", "") // app.Start does not let it in
	env := startHA(t, haOpts{network: true})
	id := createSandbox(t, env.apiA)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := bareReplica(t, filepath.Join(env.dir, "shared.db"), "another"+netSecret, func(c *gateway.Config) {
		c.RelayListener, c.RelayAdvertise = ln, ln.Addr().String()
	})
	env.apiB.base = c.URL
	wantNoRelay(t, env, id, "another secret")
	if code, body := env.apiB.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusServiceUnavailable {
		t.Errorf("create: %d %s, want 503", code, body)
	}
}

// The replica in the middle of a stream dies. The stream ends with an error,
// also when the whole host disappears and nothing closes its connections, and
// the other replica goes on with the node.
func TestHANetworkRelayReplicaDies(t *testing.T) {
	for name, c := range map[string]struct {
		die    func(*relayWire)
		within time.Duration
	}{
		"process": {(*relayWire).cut, 5 * time.Second},
		"host":    {(*relayWire).freeze, 20 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			env := startHA(t, haOpts{network: true})
			id := createSandbox(t, env.apiB)
			up, ended := make(chan struct{}), make(chan error, 1)
			go func() {
				_, err := env.apiB.sandbox(id).ExecStream(context.Background(), proto.ExecRequest{Shell: "echo up; sleep 25"}, func(ev proto.ExecEvent) {
					if ev.Type == "stdout" {
						close(up)
					}
				})
				ended <- err
			}()
			select {
			case <-up:
			case err := <-ended:
				t.Fatalf("the stream ended before anything happened: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("no output")
			}
			env.front.SetTarget(env.b.URL)
			c.die(env.wire)
			env.a.Close()
			start := time.Now()
			select {
			case err := <-ended:
				if err == nil {
					t.Error("the stream ended as if the command had")
				}
				t.Logf("ended after %s: %v", time.Since(start).Round(time.Millisecond), err)
			case <-time.After(c.within):
				t.Fatalf("the stream still waits after %s", c.within)
			}
			waitFor(t, 15*time.Second, "the node on the other replica", func() bool {
				res, err := env.apiB.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "echo on"})
				return err == nil && res.Stdout == "on\n"
			})
		})
	}
}

// While replicas change from the socket to the network, on one host, both kinds
// reach each other.
func TestHARelayKindsTogether(t *testing.T) {
	env := startHA(t, haOpts{}) // sockets, in one data directory
	secret, err := os.ReadFile(filepath.Join(env.dir, "cluster-secret"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := bareReplica(t, filepath.Join(env.dir, "safepit.db"), strings.TrimSpace(string(secret)), func(c *gateway.Config) {
		c.JoinToken = env.a.JoinToken
		c.RelayListener, c.RelayAdvertise = ln, ln.Addr().String()
	})
	id := createSandbox(t, env.apiA)
	run := func(base, what string) error {
		api := *env.apiA
		api.base = base
		res, err := api.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "echo ok"})
		if err == nil && res.Stdout != "ok\n" {
			err = fmt.Errorf("output %q", res.Stdout)
		}
		if err != nil {
			err = fmt.Errorf("%s: %w", what, err)
		}
		return err
	}
	if err := run(c.URL, "from the network to a socket"); err != nil {
		t.Fatal(err)
	}
	env.front.SetTarget(c.URL)
	env.a.Close()
	waitFor(t, 10*time.Second, "the node on the replica on the network", func() bool { return run(c.URL, "") == nil })
	waitFor(t, 10*time.Second, "a call from a socket to the network", func() bool { return run(env.b.URL, "") == nil })
}

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// tcpFront is a tiny TCP forwarder standing in for the load balancer / shared
// port in front of the gateway replicas. All node connections go to one
// target until the test switches it (like a rolling restart of the replica
// the node was connected to).
type tcpFront struct {
	ln     net.Listener
	mu     sync.Mutex
	target string
}

func newTCPFront(t *testing.T, target string) *tcpFront {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &tcpFront{ln: ln, target: target}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *tcpFront) URL() string { return "http://" + f.ln.Addr().String() }

func (f *tcpFront) SetTarget(target string) {
	f.mu.Lock()
	f.target = target
	f.mu.Unlock()
}

func (f *tcpFront) targetAddr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.target
}

func (f *tcpFront) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			u, err := url.Parse(f.targetAddr())
			if err != nil {
				c.Close()
				return
			}
			d, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
			if err != nil {
				c.Close()
				return
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				io.Copy(d, c)
				if tc, ok := d.(*net.TCPConn); ok {
					tc.CloseWrite()
				}
			}()
			go func() {
				defer wg.Done()
				io.Copy(c, d)
				if tc, ok := c.(*net.TCPConn); ok {
					tc.CloseWrite()
				}
			}()
			wg.Wait()
			c.Close()
			d.Close()
		}(c)
	}
}

type haOpts struct {
	rateLimit   float64
	rateBurst   int
	maxPerOwner int
	directNode  bool
	network     bool         // replicas as on two hosts (relay_test.go)
	origins     string       // of pages that may use browser tokens; turns the admin API on
	logger      *slog.Logger // of the replicas
}

type haEnv struct {
	t      *testing.T
	dir    string
	a, b   *app.App
	node   *node.Node
	front  *tcpFront
	wire   *relayWire // network: what replica B goes through to reach A
	key    string
	apiA   *api
	apiB   *api
	ctx    context.Context
	cancel context.CancelFunc
}

// startHA starts replica A, a node joined in tunnel mode (all its connections
// go through front to A), and replica B sharing the same SQLite file and data
// dir. Each replica has its own relay socket in <dir>/replicas and shares
// <dir>/cluster-secret.
func startHA(t *testing.T, opts haOpts) *haEnv {
	t.Helper()
	// Short directory: the Unix relay socket path must stay under sun_path's
	// limit (104 bytes on macOS, 108 on Linux).
	dir, err := os.MkdirTemp("", "spha")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	dbPath := filepath.Join(dir, "safepit.db")
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	adminListen, gwLog := "", lg
	if opts.origins != "" {
		adminListen = "127.0.0.1:0"
	}
	if opts.logger != nil {
		gwLog = opts.logger
	}
	startGW := func() *app.App {
		a, err := app.Start(context.Background(), app.Config{
			Role: "gateway", Listen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + dbPath,
			Domain: "safepit-test.local", HA: true, ReaperInterval: 30 * time.Millisecond,
			RateLimit: opts.rateLimit, RateBurst: opts.rateBurst, MaxSandboxesPerOwner: opts.maxPerOwner,
			AdminListen: adminListen, BrowserOrigins: opts.origins, Logger: gwLog,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
	var wire *relayWire
	if opts.network {
		wire = newRelayWire(t)
		startGW = networkReplicas(t, dir, wire)
	}
	a := startGW()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	front := newTCPFront(t, a.URL)
	rt, err := runtime.NewLocal(filepath.Join(dir, "node-runtime"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(dir, "node-snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{ID: "node1", Runtime: rt, Snapshots: snaps, Logger: lg})
	t.Cleanup(func() { cancel(); n.Close() })
	jc := node.JoinConfig{GatewayURL: front.URL(), JoinToken: a.JoinToken}
	if opts.directNode {
		srv := httptest.NewServer(n.Handler())
		t.Cleanup(srv.Close)
		jc.AdvertiseURL = srv.URL
	}
	if err := n.Join(ctx, jc); err != nil {
		t.Fatal(err)
	}
	if !opts.directNode {
		waitFor(t, 5*time.Second, "node tunnels parked on replica A", func() bool {
			routes, err := a.Store.(store.NodeRouteStore).ListNodeRoutes(ctx, "node1", "", time.Now().UTC().Add(-10*time.Second), time.Now().UTC().Add(-10*time.Second))
			return err == nil && len(routes) == 1 && routes[0].ID == a.Gateway.ReplicaID()
		})
	}
	key, err := a.Gateway.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	b := startGW()
	if a.JoinToken == "" || a.JoinToken != b.JoinToken {
		t.Fatalf("HA replicas do not share the join token: %q vs %q", a.JoinToken, b.JoinToken)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}
	return &haEnv{
		t: t, dir: dir, a: a, b: b, node: n, front: front, wire: wire, key: key,
		apiA: &api{t: t, base: a.URL, key: key, hc: hc},
		apiB: &api{t: t, base: b.URL, key: key, hc: hc},
		ctx:  ctx, cancel: cancel,
	}
}

func waitFor(t *testing.T, max time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(max)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHAGatewayRelay: the node's tunnel connections all go to replica A;
// calls sent to replica B (create, exec JSON, exec SSE, files, WebSocket
// preview) succeed through B's relay to A.
func TestHAGatewayRelay(t *testing.T) { testGatewayRelay(t, startHA(t, haOpts{})) }

func testGatewayRelay(t *testing.T, env *haEnv) {
	c := env.apiB
	ctx := context.Background()

	var sb proto.Sandbox
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create on replica B: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	if sb.NodeID != "node1" || sb.State != proto.StateRunning {
		t.Fatalf("created sandbox: %+v", sb)
	}

	// Exec JSON through B -> relay -> A -> node -> guest.
	g := c.sandbox(sb.ID)
	res, err := g.Exec(ctx, proto.ExecRequest{Shell: "echo ok"})
	if err != nil || res.ExitCode != 0 || res.Stdout != "ok\n" {
		t.Fatalf("exec via B: %+v %v", res, err)
	}

	// Exec SSE through B.
	var streamed string
	exit, err := g.ExecStream(ctx, proto.ExecRequest{Shell: "for i in 1 2 3; do echo $i; done"}, func(ev proto.ExecEvent) {
		if ev.Type == "stdout" {
			streamed += ev.Data
		}
	})
	if err != nil || exit != 0 || streamed != "1\n2\n3\n" {
		t.Fatalf("exec SSE via B: exit=%d err=%v out=%q", exit, err, streamed)
	}

	// Files through B.
	if err := g.WriteFile(ctx, "/project/ha.txt", []byte("via relay\n")); err != nil {
		t.Fatalf("write file via B: %v", err)
	}
	data, err := g.ReadFile(ctx, "/project/ha.txt")
	if err != nil || string(data) != "via relay\n" {
		t.Fatalf("read file via B: %q %v", data, err)
	}
	list, err := g.ListFiles(ctx, "/project")
	if err != nil || len(list) != 1 || list[0].Name != "ha.txt" {
		t.Fatalf("list files via B: %+v %v", list, err)
	}

	// WebSocket preview through B (Upgrade carried across the relay).
	port, _ := startWSEcho(t)
	host := fmt.Sprintf("%d-%s.safepit.safepit-test.local", port, sb.ID)
	wsRoundTrip(t, c.base, host)
}

// TestHADirectNodeReachableFromEveryReplica: a direct-mode node (with a URL)
// is reachable from replica B without relay.
func TestHADirectNodeReachableFromEveryReplica(t *testing.T) {
	env := startHA(t, haOpts{directNode: true})
	// The node token is random and stored encrypted at rest, never in clear.
	if n, err := env.a.Store.GetNode(context.Background(), "node1"); err != nil {
		t.Fatal(err)
	} else if n.TokenEnc == "" || strings.Contains(n.TokenEnc, "spn_") {
		t.Fatalf("direct node token not encrypted at rest: %q", n.TokenEnc)
	}
	var sb proto.Sandbox
	if code, body := env.apiB.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create on replica B with direct node: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	res, err := env.apiB.sandbox(sb.ID).Exec(context.Background(), proto.ExecRequest{Shell: "echo direct"})
	if err != nil || res.Stdout != "direct\n" {
		t.Fatalf("exec direct node via B: %+v %v", res, err)
	}
}

// TestHAFailoverAndReaper: replica A leads and holds the node; stopping A
// gracefully lets the node reconnect to B and the reaper lease move to B.
// Expired sandboxes are reaped exactly once across replicas.
func TestHAFailoverAndReaper(t *testing.T) { testFailoverAndReaper(t, haOpts{}) }

func testFailoverAndReaper(t *testing.T, opts haOpts) {
	env := startHA(t, opts)
	ctx := context.Background()

	waitFor(t, 5*time.Second, "replica A to hold the reaper lease", func() bool {
		return env.a.Gateway.IsLeader() && !env.b.Gateway.IsLeader()
	})

	var sb proto.Sandbox
	if code, body := env.apiB.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create on B: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	g := env.apiB.sandbox(sb.ID)
	if res, err := g.Exec(ctx, proto.ExecRequest{Shell: "echo ok"}); err != nil || res.Stdout != "ok\n" {
		t.Fatalf("exec via B before failover: %+v %v", res, err)
	}

	// Expire a sandbox while A leads: it is reaped once (destroy usage event).
	var exp proto.Sandbox
	if code, body := env.apiA.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{TimeoutSec: 3600}); code != http.StatusCreated {
		t.Fatalf("create expiring: %d %s", code, body)
	} else if err := json.Unmarshal(body, &exp); err != nil {
		t.Fatal(err)
	}
	expireSandbox(t, env, exp.ID)
	waitGone(t, env.apiA, exp.ID)
	assertDestroyedOnce(t, env, exp.ID)

	// Stop replica A gracefully; point the front at B first (like a load
	// balancer seeing A drain). The node reconnects to B.
	env.front.SetTarget(env.b.URL)
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := env.a.Shutdown(sctx)
	cancel()
	if err != nil {
		t.Fatalf("graceful shutdown of A: %v", err)
	}
	waitFor(t, 5*time.Second, "replica B to take the reaper lease", func() bool {
		return env.b.Gateway.IsLeader()
	})
	waitFor(t, 5*time.Second, "node to reconnect to replica B", func() bool {
		routes, err := env.b.Store.(store.NodeRouteStore).ListNodeRoutes(ctx, "node1", "", time.Now().UTC().Add(-10*time.Second), time.Now().UTC().Add(-10*time.Second))
		return err == nil && len(routes) >= 1 && routes[0].ID == env.b.Gateway.ReplicaID()
	})
	waitFor(t, 5*time.Second, "exec on replica B after failover", func() bool {
		res, err := g.Exec(ctx, proto.ExecRequest{Shell: "echo ok"})
		return err == nil && res.Stdout == "ok\n"
	})

	// A new sandbox created on B after failover works and is reaped once by
	// the new lease holder.
	var sb2 proto.Sandbox
	if code, body := env.apiB.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{TimeoutSec: 3600}); code != http.StatusCreated {
		t.Fatalf("create after failover: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb2); err != nil {
		t.Fatal(err)
	}
	if res, err := env.apiB.sandbox(sb2.ID).Exec(ctx, proto.ExecRequest{Shell: "echo after"}); err != nil || res.Stdout != "after\n" {
		t.Fatalf("exec on new sandbox after failover: %+v %v", res, err)
	}
	expireSandbox(t, env, sb2.ID)
	waitGone(t, env.apiB, sb2.ID)
	assertDestroyedOnce(t, env, sb2.ID)
}

// The helpers below read the shared database through replica B: a test may
// have stopped A, which closes its own handle.
func expireSandbox(t *testing.T, env *haEnv, id string) {
	t.Helper()
	past := time.Now().UTC().Add(-time.Second)
	if err := env.b.Store.SetSandboxExpiry(context.Background(), id, &past); err != nil {
		t.Fatal(err)
	}
}

func waitGone(t *testing.T, c *api, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+c.key)
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandbox %s still present (status %d)", id, resp.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertDestroyedOnce(t *testing.T, env *haEnv, id string) {
	t.Helper()
	countDestroys := func() (int, []store.UsageEvent) {
		usage, err := env.b.Store.ListUsage(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, u := range usage {
			if u.Kind == "destroy" {
				n++
			}
		}
		return n, usage
	}
	// The record is soft-deleted before the destroy usage event is appended.
	waitFor(t, 3*time.Second, "destroy usage event for "+id, func() bool {
		n, _ := countDestroys()
		return n >= 1
	})
	// Give a second (wrong) reaper a moment to show up; the event must stay 1.
	time.Sleep(100 * time.Millisecond)
	n, usage := countDestroys()
	if n != 1 {
		t.Fatalf("sandbox %s destroy usage events = %d, want 1 (%+v)", id, n, usage)
	}
	if _, err := env.node.Get(id); !errors.Is(err, runtime.ErrNotFound) {
		t.Fatalf("node still has sandbox %s: %v", id, err)
	}
}

// TestHAQuotaAcrossReplicas: concurrent creates split across A and B share a
// quota of 2; exactly 2 succeed.
func TestHAQuotaAcrossReplicas(t *testing.T) {
	env := startHA(t, haOpts{maxPerOwner: 2})
	const n = 8
	startCh := make(chan struct{})
	results := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		c := env.apiA
		if i%2 == 1 {
			c = env.apiB
		}
		go func(c *api) {
			defer wg.Done()
			<-startCh
			req, _ := http.NewRequest("POST", c.base+"/v1/sandboxes", http.NoBody)
			req.Header.Set("Authorization", "Bearer "+c.key)
			req.Header.Set("Content-Type", "application/json")
			resp, err := c.hc.Do(req)
			if err != nil {
				results <- -1
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			results <- resp.StatusCode
		}(c)
	}
	close(startCh)
	wg.Wait()
	close(results)
	created, limited, other := 0, 0, 0
	for code := range results {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			limited++
		default:
			other++
		}
	}
	if created != 2 || limited != n-2 || other != 0 {
		t.Fatalf("HA concurrent creates max=2: created=%d limited=%d other=%d", created, limited, other)
	}
	list, err := env.a.Store.ListSandboxes(context.Background(), "o1")
	if err != nil || len(list) != 2 {
		t.Fatalf("sandboxes after HA concurrent creates: %d %v", len(list), err)
	}
}

// TestHARateLimitAcrossReplicas: requests split across A and B share one
// 1-second window (limit 2 per window).
func TestHARateLimitAcrossReplicas(t *testing.T) {
	env := startHA(t, haOpts{rateLimit: 2, rateBurst: 2})
	// Start right after a second boundary so all requests fall in one window.
	for time.Now().Nanosecond() > 100_000_000 {
		time.Sleep(5 * time.Millisecond)
	}
	do := func(c *api) (int, string) {
		req, _ := http.NewRequest("GET", c.base+"/v1/sandboxes", nil)
		req.Header.Set("Authorization", "Bearer "+c.key)
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Retry-After")
	}
	codes := make([]int, 0, 6)
	for i := 0; i < 6; i++ {
		c := env.apiA
		if i%2 == 1 {
			c = env.apiB
		}
		code, retry := do(c)
		codes = append(codes, code)
		if code == http.StatusTooManyRequests && retry == "" {
			t.Fatal("429 missing Retry-After")
		}
	}
	ok, limited := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
			limited++
		}
	}
	if ok != 2 || limited != 4 {
		t.Fatalf("rate limit across replicas: codes=%v (want 2x200, 4x429)", codes)
	}
}

// TestHAJoinTokenSharedEncrypted: two HA replicas share one random join token,
// stored encrypted under the cluster secret (never in clear); an explicit
// --join-token still wins and is shared by later replicas.
func TestHAJoinTokenSharedEncrypted(t *testing.T) {
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	newDir := func() string {
		d, err := os.MkdirTemp("", "spha")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	start := func(dir, dbPath, joinToken string) *app.App {
		a, err := app.Start(ctx, app.Config{
			Role: "gateway", Listen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + dbPath,
			Domain: "safepit-test.local", HA: true, JoinToken: joinToken, Logger: lg,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}

	dir := newDir()
	dbPath := filepath.Join(dir, "safepit.db")
	a := start(dir, dbPath, "")
	b := start(dir, dbPath, "")
	if !strings.HasPrefix(a.JoinToken, "spj_") || a.JoinToken != b.JoinToken {
		t.Fatalf("join tokens: A=%q B=%q", a.JoinToken, b.JoinToken)
	}
	enc, err := a.Store.(store.SettingsStore).GetSetting(ctx, "join_token_enc")
	if err != nil {
		t.Fatal(err)
	}
	if enc == "" || enc == a.JoinToken || strings.Contains(enc, a.JoinToken) {
		t.Fatalf("join token stored in clear or missing: %q", enc)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cluster-secret"))
	if err != nil {
		t.Fatal(err)
	}
	dec, err := cluster.Decrypt(strings.TrimSpace(string(raw)), enc)
	if err != nil || dec != a.JoinToken {
		t.Fatalf("stored join token does not decrypt to the shared token: %v", err)
	}

	// Explicit join token wins and is shared with a later replica.
	dir2 := newDir()
	dbPath2 := filepath.Join(dir2, "safepit.db")
	const explicit = "spj_explicit_join_token_value"
	c := start(dir2, dbPath2, explicit)
	d := start(dir2, dbPath2, "")
	if c.JoinToken != explicit || d.JoinToken != explicit {
		t.Fatalf("explicit join token not shared: C=%q D=%q", c.JoinToken, d.JoinToken)
	}
}

// TestHARegisterRules: a node ID that already exists and has a fresh
// heartbeat cannot be re-registered with only the join token (409); its
// current node token still works. Re-registering with the current token
// succeeds and rotates the token; a stale node may re-register with the join
// token and its old token stops working.
func TestHARegisterRules(t *testing.T) {
	env := startHA(t, haOpts{})
	ctx := context.Background()
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}

	post := func(path, bearer string, body any, hdr map[string]string) (int, []byte) {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("POST", env.a.URL+path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}
	registerNode := func(id, nodeToken string) (int, proto.RegisterNodeResponse) {
		t.Helper()
		hdr := map[string]string{}
		if nodeToken != "" {
			hdr[proto.HeaderNodeToken] = nodeToken
		}
		code, body := post("/internal/v1/nodes/register", env.a.JoinToken, map[string]any{"id": id, "runtime": "local"}, hdr)
		var out proto.RegisterNodeResponse
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("register %s: %v (%s)", id, err, body)
			}
		}
		return code, out
	}
	heartbeat := func(id, nodeToken string) int {
		t.Helper()
		code, _ := post("/internal/v1/nodes/"+id+"/heartbeat", nodeToken, map[string]any{}, nil)
		return code
	}

	// 1. The online node joined by startHA cannot be hijacked with the join
	// token alone (or a wrong node token); its row and token stay unchanged.
	before, err := env.a.Store.GetNode(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := registerNode("node1", ""); code != http.StatusConflict {
		t.Fatalf("hijack with join token only: %d, want 409", code)
	}
	if code, _ := registerNode("node1", "spn_wrong"); code != http.StatusConflict {
		t.Fatalf("hijack with wrong node token: %d, want 409", code)
	}
	after, err := env.a.Store.GetNode(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	if after.TokenHash != before.TokenHash || after.TokenEnc != before.TokenEnc {
		t.Fatal("failed hijack changed the existing node row")
	}
	var sb proto.Sandbox
	if code, body := env.apiB.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create after failed hijack: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	if res, err := env.apiB.sandbox(sb.ID).Exec(ctx, proto.ExecRequest{Shell: "echo ok"}); err != nil || res.Stdout != "ok\n" {
		t.Fatalf("existing node token no longer works: %+v %v", res, err)
	}

	// 2. A fresh node: hijack refused, re-register with its token succeeds
	// and rotates the token (old token rejected, new token accepted).
	code, tok1 := registerNode("node-online", "")
	if code != http.StatusOK || !strings.HasPrefix(tok1.NodeToken, "spn_") {
		t.Fatalf("register node-online: %d %+v", code, tok1)
	}
	if code, _ := registerNode("node-online", ""); code != http.StatusConflict {
		t.Fatalf("online re-register without token: %d, want 409", code)
	}
	if code, _ := registerNode("node-online", "spn_wrong"); code != http.StatusConflict {
		t.Fatalf("online re-register with wrong token: %d, want 409", code)
	}
	code, tok2 := registerNode("node-online", tok1.NodeToken)
	if code != http.StatusOK || tok2.NodeToken == "" || tok2.NodeToken == tok1.NodeToken {
		t.Fatalf("re-register with current token: %d %+v", code, tok2)
	}
	if hb := heartbeat("node-online", tok1.NodeToken); hb == http.StatusNoContent {
		t.Fatal("old node token accepted after rotation")
	}
	if hb := heartbeat("node-online", tok2.NodeToken); hb != http.StatusNoContent {
		t.Fatalf("new node token rejected: %d", hb)
	}

	// 3. A stale node may be re-registered with just the join token; its old
	// token stops working and the new one works.
	code, staleOld := registerNode("node-stale", "")
	if code != http.StatusOK {
		t.Fatalf("register node-stale: %d", code)
	}
	n, err := env.a.Store.GetNode(ctx, "node-stale")
	if err != nil {
		t.Fatal(err)
	}
	n.LastHeartbeat = time.Now().UTC().Add(-2 * time.Hour)
	if err := env.a.Store.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	code, staleNew := registerNode("node-stale", "")
	if code != http.StatusOK || staleNew.NodeToken == "" || staleNew.NodeToken == staleOld.NodeToken {
		t.Fatalf("stale re-register with join token: %d %+v", code, staleNew)
	}
	if hb := heartbeat("node-stale", staleOld.NodeToken); hb == http.StatusNoContent {
		t.Fatal("stale node old token accepted after re-register")
	}
	if hb := heartbeat("node-stale", staleNew.NodeToken); hb != http.StatusNoContent {
		t.Fatalf("stale node new token rejected: %d", hb)
	}
}

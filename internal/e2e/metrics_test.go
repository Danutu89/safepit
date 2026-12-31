package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// scrape reads the metrics of a, as Prometheus does.
func scrape(t *testing.T, url string) (text string, values map[string]float64) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics: %d %v", resp.StatusCode, err)
	}
	values = map[string]float64{}
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		v, err := strconv.ParseFloat(strings.TrimSpace(line[i+1:]), 64)
		if err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		if _, twice := values[line[:i]]; twice {
			t.Errorf("%s is there twice", line[:i])
		}
		values[line[:i]] = v
	}
	return string(b), values
}

var labelValue = regexp.MustCompile(`[{,]([a-z]+)="((?:[^"\\]|\\.)*)"`)

// The metrics show what the server does, and nothing of whom it does it for: no
// id of a sandbox, an owner, a key or a node, and no host, path or name from the
// traffic.
func TestMetricsShowWorkAndNobody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello") }))
	defer upstream.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer broken.Close()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()

	dir := t.TempDir()
	a, c := start(t, app.Config{MetricsListen: "127.0.0.1:0", AdminListen: "127.0.0.1:0", DataDir: dir, NodeID: "node-of-somebody",
		Store: "sqlite:" + filepath.Join(dir, "sp.db"), IdleTimeout: 0, TickInterval: 20 * time.Millisecond, HibernateAfter: 50 * time.Millisecond})
	ctx := context.Background()

	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Name: "name-of-somebody", Metadata: map[string]string{"meta-of-somebody": "x"},
		Egress: &proto.EgressPolicy{AllowDomains: []string{"localhost"}, BlockPrivate: new(bool)}}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	g := c.sandbox(sb.ID)
	secretHost := "host-of-somebody.example"
	for _, cmd := range []string{
		"curl -s -x $HTTP_PROXY " + strings.Replace(upstream.URL, "127.0.0.1", "localhost", 1),
		"curl -s -x $HTTP_PROXY http://" + secretHost + "/",
	} {
		if res, err := g.Exec(ctx, proto.ExecRequest{Shell: cmd}); err != nil {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
	}
	big := bytes.Repeat([]byte("x"), 100_000)
	if err := g.WriteFile(ctx, "file-of-somebody", big); err != nil {
		t.Fatal(err)
	}
	if b, err := g.ReadFile(ctx, "file-of-somebody"); err != nil || len(b) != len(big) {
		t.Fatalf("read: %d %v", len(b), err)
	}
	ptyRoundTrip(t, c, sb.ID)
	cl, err := client.New(client.Config{BaseURL: c.base, APIKey: c.key, HTTPClient: c.hc})
	if err != nil {
		t.Fatal(err)
	}
	tun, err := cl.OpenTunnel(ctx, sb.ID, echo.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tun.Write(big[:5000]); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(tun, make([]byte, 5000)); err != nil {
		t.Fatal(err)
	}
	preview := func(srv *httptest.Server, want int) {
		t.Helper()
		_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
		req, _ := http.NewRequest("GET", c.base+"/path-of-somebody?q=query-of-somebody", nil)
		req.Host = port + "-" + sb.ID + ".safepit.safepit-test.local"
		resp, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("preview: %d, want %d", resp.StatusCode, want)
		}
	}
	preview(upstream, 200)
	preview(broken, 500)
	c.do("GET", "/v1/sandboxes/sb-of-nobody", nil, nil)
	c.do("GET", "/route-of-somebody", nil, nil)
	c.do("METHODOFSOMEBODY", "/v1/sandboxes", nil, nil)

	_, during := scrape(t, a.MetricsURL)
	if during[`safepit_open_connections{kind="tunnel"}`] != 1 {
		t.Errorf("open tunnels: %v, want 1", during[`safepit_open_connections{kind="tunnel"}`])
	}
	tun.Close()
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, nil); code != 200 {
		t.Fatalf("pause: %d", code)
	}
	waitFor(t, 10*time.Second, "the sandbox sleeps", func() bool {
		ns, err := a.Node.Get(sb.ID)
		return err == nil && ns.State == proto.StateHibernated
	})
	_, asleep := scrape(t, a.MetricsURL)
	if asleep[`safepit_node_sandboxes{state="hibernated"}`] != 1 || asleep["safepit_node_memory_reserved_bytes"] != 0 {
		t.Errorf("asleep: %v sandboxes, %v bytes", asleep[`safepit_node_sandboxes{state="hibernated"}`], asleep["safepit_node_memory_reserved_bytes"])
	}
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/resume", nil, nil); code != 200 {
		t.Fatalf("resume: %d", code)
	}

	text, v := scrape(t, a.MetricsURL)
	for name, want := range map[string]float64{
		`safepit_http_requests_total{route="POST /v1/sandboxes",code="2xx"}`:               1,
		`safepit_http_request_duration_seconds_count{route="POST /v1/sandboxes"}`:          1,
		`safepit_http_requests_total{route="GET /v1/sandboxes/{id}",code="4xx"}`:           1,
		`safepit_http_requests_total{route="GET /v1/sandboxes/{id}/pty",code="1xx"}`:       1,
		`safepit_http_requests_total{route="preview",code="2xx"}`:                          1,
		`safepit_http_requests_total{route="preview",code="app"}`:                          1,
		`safepit_http_requests_total{route="preview",code="5xx"}`:                          0,
		`safepit_http_bytes_total{kind="files",direction="in"}`:                            100_000,
		`safepit_http_bytes_total{kind="preview",direction="out"}`:                         5,
		`safepit_node_operation_duration_seconds_count{operation="create",result="ok"}`:    1,
		`safepit_node_operation_duration_seconds_count{operation="wake",result="ok"}`:      1,
		`safepit_node_operation_duration_seconds_count{operation="hibernate",result="ok"}`: 1,
		`safepit_node_egress_requests_total{result="allowed"}`:                             1,
		`safepit_node_egress_requests_total{result="denied"}`:                              1,
		`safepit_node_sandboxes{state="running"}`:                                          1,
		`safepit_node_memory_reserved_bytes`:                                               512 << 20,
		`safepit_gateway_nodes{of="installation",state="ready"}`:                           1,
		`safepit_gateway_nodes{of="owners",state="ready"}`:                                 0,
		`safepit_gateway_store_up`:                                                         1,
		`safepit_gateway_queue_length`:                                                     0,
		`safepit_gateway_webhook_deliveries_pending`:                                       0,
		`safepit_gateway_nodes_connected`:                                                  1,
		`safepit_db_connections_max{pool="write"}`:                                         1,
		`safepit_node_sandboxes_lost_total{reason="stopped"}`:                              0,
	} {
		if got, ok := v[name]; !ok || got != want {
			t.Errorf("%s = %v (%v), want %v", name, got, ok, want)
		}
	}
	for name, least := range map[string]float64{
		`safepit_http_bytes_total{kind="files",direction="out"}`:    100_000,
		`safepit_http_bytes_total{kind="tunnel",direction="in"}`:    5000,
		`safepit_http_bytes_total{kind="tunnel",direction="out"}`:   5000,
		`safepit_http_bytes_total{kind="terminal",direction="out"}`: 1,
		`safepit_http_bytes_total{kind="terminal",direction="in"}`:  1,
		`safepit_node_sandbox_bytes_total{direction="in"}`:          5,
		`safepit_node_sandbox_bytes_total{direction="out"}`:         100_000,
		`safepit_db_query_duration_seconds_count{kind="read"}`:      1,
		`safepit_db_query_duration_seconds_count{kind="write"}`:     1,
		`safepit_gateway_tunnels_free`:                              1,
		`process_cpu_seconds_total`:                                 0.001,
	} {
		if v[name] < least {
			t.Errorf("%s = %v, want at least %v", name, v[name], least)
		}
	}

	keys, err := a.Store.(store.Store).ListAPIKeys(ctx)
	if err != nil || len(keys) == 0 {
		t.Fatal(err)
	}
	owner := keys[0].OwnerID
	for what, s := range map[string]string{"sandbox": sb.ID, "key": keys[0].ID, "API key": c.key, "prefix of the key": keys[0].Prefix, "anything named": "of-somebody", "method": "SOMEBODY",
		"port": strings.TrimPrefix(upstream.URL, "http://127.0.0.1:"), "address": "127.0.0.1", "data directory": dir} {
		if strings.Contains(text, s) {
			t.Errorf("the metrics have the %s %q", what, s)
		}
	}
	for _, m := range labelValue.FindAllStringSubmatch(text, -1) {
		if m[2] == owner {
			t.Errorf("the label %s has the owner %q", m[1], owner)
		}
	}
}

// Only a private address may have the metrics, and only if somebody asks for it.
func TestMetricsAreOffAndPrivate(t *testing.T) {
	a, _ := start(t, app.Config{})
	if a.MetricsURL != "" {
		t.Errorf("metrics at %s without --metrics-listen", a.MetricsURL)
	}
	resp, err := http.Get(a.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/metrics on the public address: %d", resp.StatusCode)
	}
	for _, addr := range []string{":9464", "0.0.0.0:9464", "[::]:9464", "8.8.8.8:9464", "example.com:9464", "localhost:9464", "[::ffff:8.8.8.8]:9464", "127.0.0.1"} {
		if a, err := app.Start(t.Context(), app.Config{Runtime: "local", MetricsListen: addr, Logger: slog.New(slog.DiscardHandler)}); err == nil {
			a.Close()
			t.Errorf("--metrics-listen %s was accepted", addr)
		} else if !strings.Contains(err.Error(), "--metrics-listen") {
			t.Errorf("--metrics-listen %s: %v", addr, err)
		}
	}
	if _, err := app.Start(t.Context(), app.Config{Runtime: "local", BackupStamp: "x", Logger: slog.New(slog.DiscardHandler)}); err == nil {
		t.Error("--backup-stamp without --metrics-listen was accepted")
	}
}

// What the database doesn't say is not shown as 0.
func TestMetricsWithoutADatabase(t *testing.T) {
	dir := t.TempDir()
	a, _ := start(t, app.Config{MetricsListen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db")})
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	_, v := scrape(t, a.MetricsURL)
	if up, ok := v["safepit_gateway_store_up"]; !ok || up != 0 {
		t.Errorf("store up: %v %v", up, ok)
	}
	if _, ok := v[`safepit_gateway_sandboxes{state="running"}`]; ok {
		t.Error("it says how many sandboxes there are")
	}
	if _, ok := v[`safepit_node_sandboxes{state="running"}`]; !ok {
		t.Error("the node's own are gone too")
	}
}

// A request through another replica is counted on both.
func TestMetricsOfReplicas(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "spm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	gw := func() *app.App {
		a, err := app.Start(t.Context(), app.Config{Role: "gateway", HA: true, DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"),
			Domain: "safepit-test.local", MetricsListen: "127.0.0.1:0", Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
	a := gw()
	n, err := app.Start(t.Context(), app.Config{Role: "node", NodeID: "n1", Runtime: "local", DataDir: filepath.Join(dir, "node"), GatewayURL: a.URL, JoinToken: a.JoinToken,
		MetricsListen: "127.0.0.1:0", Capacity: 7, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	waitFor(t, 10*time.Second, "the node's tunnels", func() bool {
		routes, err := a.Store.(store.NodeRouteStore).ListNodeRoutes(t.Context(), "n1", "", time.Now().UTC().Add(-10*time.Second), time.Now().UTC().Add(-10*time.Second))
		return err == nil && len(routes) == 1
	})
	b := gw()
	c := &api{t: t, base: b.URL, key: a.APIKey, hc: &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}}
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, nil); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	_, ofA := scrape(t, a.MetricsURL)
	_, ofB := scrape(t, b.MetricsURL)
	_, ofNode := scrape(t, n.MetricsURL)
	if in := ofA[`safepit_gateway_relay_requests_total{result="in"}`]; in < 1 {
		t.Errorf("A got %v requests from B", in)
	}
	if out := ofB[`safepit_gateway_relay_requests_total{result="out"}`]; out < 1 || ofB["safepit_gateway_relay_duration_seconds_count"] != out {
		t.Errorf("B sent %v requests to A, and timed %v", out, ofB["safepit_gateway_relay_duration_seconds_count"])
	}
	if ofA[`safepit_gateway_sandboxes{state="running"}`] != 1 || ofB[`safepit_gateway_sandboxes{state="running"}`] != 1 {
		t.Error("the replicas don't show the same database")
	}
	if ofNode["safepit_node_sandboxes_max"] != 7 || ofNode[`safepit_node_sandboxes{state="running"}`] != 1 {
		t.Errorf("the node: %v of %v", ofNode[`safepit_node_sandboxes{state="running"}`], ofNode["safepit_node_sandboxes_max"])
	}
	for name := range ofNode {
		if strings.HasPrefix(name, "safepit_gateway_") || strings.HasPrefix(name, "safepit_http_") || strings.HasPrefix(name, "safepit_db_") {
			t.Errorf("a node without a gateway has %s", name)
		}
	}
}

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func createSandbox(t *testing.T, c *api) string {
	t.Helper()
	var sb proto.Sandbox
	code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	return sb.ID
}

func stateOf(t *testing.T, c *api, id string) string {
	t.Helper()
	var sb proto.Sandbox
	if code := c.do("GET", "/v1/sandboxes/"+id, nil, &sb); code != http.StatusOK {
		t.Fatalf("get %s: %d", id, code)
	}
	return sb.State
}

// A joined node that restarts inside its heartbeat window comes back empty.
// Its sandboxes are gone, and the API has to say so.
func TestNodeRestartLosesItsSandboxes(t *testing.T) {
	dir := shortTemp(t)
	gw := plainGateway(t, app.Config{
		DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
		Domain: "safepit-test.local", MaxSandboxesPerOwner: 3,
	})
	key, err := gw.Gateway.CreateAPIKey(t.Context(), "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	c := &api{t: t, base: gw.URL, key: key, hc: &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}}
	join := func(name string) (stop func()) {
		t.Helper()
		rt, err := runtime.NewLocal(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		snaps, err := snapshot.NewDisk(filepath.Join(dir, "snaps"))
		if err != nil {
			t.Fatal(err)
		}
		n := node.New(node.Config{
			ID: "node1", Runtime: rt, Snapshots: snaps, TokenPath: filepath.Join(dir, "node-token"),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		t.Cleanup(func() { n.Close() })
		ctx, cancel := context.WithCancel(t.Context())
		if err := n.Join(ctx, node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}); err != nil {
			t.Fatal(err)
		}
		return cancel // the node is cut off as by a crash: nothing is destroyed
	}

	crash := join("rt1")
	first, second, third := createSandbox(t, c), createSandbox(t, c), createSandbox(t, c)
	if code, _ := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusTooManyRequests {
		t.Fatalf("over quota: %d, want 429", code)
	}
	crash()
	crash = join("rt2")
	for _, id := range []string{first, second, third} {
		waitFor(t, 15*time.Second, id+" lost", func() bool { return stateOf(t, c, id) == "lost" })
	}

	path := "/v1/sandboxes/" + first
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"POST", path + "/exec", proto.ExecRequest{Shell: "true"}},
		{"GET", path + "/files?path=/etc/hostname", nil},
		{"POST", path + "/pause", nil},
		{"POST", path + "/resume", nil},
		{"POST", path + "/fork", nil},
		{"PUT", path + "/egress", proto.EgressPolicy{}},
		{"GET", path + "/preview/3000", nil},
		{"POST", "/mcp/" + first, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}},
	} {
		code, body := c.doBody(tc.method, tc.path, tc.body)
		if code != http.StatusGone || !strings.Contains(string(body), "lost") {
			t.Errorf("%s %s: %d %s, want 410 saying it was lost", tc.method, tc.path, code, body)
		}
	}
	req, _ := http.NewRequest("GET", gw.URL+"/", nil)
	req.Host = "3000-" + first + ".safepit.safepit-test.local"
	resp, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone || !strings.Contains(string(body), "lost") {
		t.Errorf("preview: %d %s, want 410 saying it was lost", resp.StatusCode, body)
	}

	// They free the quota, and what runs on the restarted node is not touched.
	alive := createSandbox(t, c)
	var list []proto.Sandbox
	c.do("GET", "/v1/sandboxes", nil, &list)
	states := map[string]string{}
	for _, sb := range list {
		states[sb.ID] = sb.State
	}
	if len(states) != 4 || states[first] != "lost" || states[alive] != proto.StateRunning {
		t.Errorf("list = %v", states)
	}

	// Deleting one needs no node.
	if code := c.do("DELETE", path, nil, nil); code != http.StatusNoContent {
		t.Errorf("delete: %d, want 204", code)
	}
	crash()
	if code := c.do("DELETE", "/v1/sandboxes/"+second, nil, nil); code != http.StatusNoContent {
		t.Errorf("delete with the node offline: %d, want 204", code)
	}
	if code := c.do("GET", path, nil, nil); code != http.StatusNotFound {
		t.Errorf("get after delete: %d, want 404", code)
	}
	// Offline is not lost.
	if st := stateOf(t, c, alive); st != proto.StateRunning {
		t.Errorf("sandbox on an offline node is %q", st)
	}
}

// The same for the node inside `sp server --role all`.
func TestRoleAllRestartLosesItsSandboxes(t *testing.T) {
	cfg := app.Config{DataDir: shortTemp(t)}
	cfg.Store = "sqlite:" + filepath.Join(cfg.DataDir, "safepit.db")
	a, c := start(t, cfg)
	id := createSandbox(t, c)
	a.Close()
	_, c2 := start(t, cfg)
	c2.key = c.key
	waitFor(t, 15*time.Second, id+" lost", func() bool { return stateOf(t, c2, id) == "lost" })
	if alive := createSandbox(t, c2); stateOf(t, c2, alive) != proto.StateRunning {
		t.Error("a new sandbox is not running")
	}
}

// TestReportsDoNotRaceWithCreates: a report may be older than a create or a
// fork that has finished since, on another replica. The worst case, replica A
// told over and over that the node holds nothing while replica B creates and
// forks, loses no sandbox.
func TestReportsDoNotRaceWithCreates(t *testing.T) {
	env := startHA(t, haOpts{})
	raw, err := os.ReadFile(filepath.Join(env.dir, "cluster-secret"))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := env.a.Store.ListNodes(t.Context())
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes: %v, %v", nodes, err)
	}
	bearer, err := cluster.Decrypt(strings.TrimSpace(string(raw)), nodes[0].TokenEnc)
	if err != nil {
		t.Fatal(err)
	}
	stale := func() (int, error) {
		req, _ := http.NewRequest("POST", env.a.URL+"/internal/v1/nodes/"+nodes[0].ID+"/heartbeat", strings.NewReader(`{"sandbox_ids":[]}`))
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}

	stop := make(chan struct{})
	reported := make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				reported <- n
				return
			default:
				if code, err := stale(); err == nil && code == http.StatusNoContent {
					n++
				}
			}
		}
	}()
	var ids []string
	for range 5 {
		ids = append(ids, createSandbox(t, env.apiB))
	}
	var child proto.Sandbox
	if code := env.apiB.do("POST", "/v1/sandboxes/"+ids[0]+"/fork", nil, &child); code != http.StatusCreated {
		t.Errorf("fork: %d", code)
	}
	close(stop)
	if n := <-reported; n == 0 {
		t.Error("no stale report was accepted")
	}
	list, err := env.a.Store.ListSandboxes(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 6 {
		t.Errorf("%d sandboxes, want 6", len(list))
	}
	for _, sb := range list {
		if sb.State != proto.StateRunning {
			t.Errorf("%s is %q", sb.ID, sb.State)
		}
	}
}

// The hibernated ones are the exception: they come back with their files, env
// and egress credentials, and are never reported lost on the way.
func TestRoleAllRestartKeepsTheHibernated(t *testing.T) {
	seen := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("X-Key")
	}))
	defer upstream.Close()

	cfg := app.Config{
		DataDir:        shortTemp(t),
		IdleTimeout:    150 * time.Millisecond,
		HibernateAfter: 1 * time.Millisecond,
		TickInterval:   20 * time.Millisecond,
	}
	cfg.Store = "sqlite:" + filepath.Join(cfg.DataDir, "safepit.db")
	a, c := start(t, cfg)
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{
		Env: map[string]string{"GREETING": "salut"},
		Egress: &proto.EgressPolicy{
			AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool),
			Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected", AllowHTTP: true}},
		},
	}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if err := c.sandbox(sb.ID).WriteFile(t.Context(), "/work/note", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, sb.ID, proto.StateHibernated, 15*time.Second)
	a.Close()

	_, c2 := start(t, cfg)
	c2.key = c.key
	if st := stateOf(t, c2, sb.ID); st != proto.StateHibernated {
		t.Fatalf("state after the restart: %s", st)
	}
	g := c2.sandbox(sb.ID)
	res, err := g.Exec(t.Context(), proto.ExecRequest{Shell: `printf '%s %s' "$GREETING" "$HTTP_PROXY"`})
	if err != nil {
		t.Fatal(err)
	}
	greeting, proxy, _ := strings.Cut(res.Stdout, " ")
	if greeting != "salut" {
		t.Errorf("env after the resume: %q", greeting)
	}
	if b, err := g.ReadFile(t.Context(), "/work/note"); err != nil || string(b) != "kept" {
		t.Errorf("file after the resume: %q, %v", b, err)
	}
	proxyURL, err := url.Parse(proxy)
	if err != nil || proxyURL.Host == "" {
		t.Fatalf("HTTP_PROXY after the resume: %q", proxy)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := hc.Get(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("egress after the resume: %d", resp.StatusCode)
	}
	if got := <-seen; got != "injected" {
		t.Errorf("credential after the resume: %q", got)
	}
}

// A sandbox whose guest dies under it: its node keeps running and says why.
func TestSandboxThatEndsByItself(t *testing.T) {
	dir := shortTemp(t)
	agent := filepath.Join(dir, "guest-agent")
	if out, err := exec.Command("go", "build", "-o", agent, "../../cmd/guest-agent").CombinedOutput(); err != nil {
		t.Fatalf("build the agent: %v\n%s", err, out)
	}
	gw := plainGateway(t, app.Config{
		DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
		Domain: "safepit-test.local", MaxSandboxesPerOwner: 2,
	})
	key, err := gw.Gateway.CreateAPIKey(t.Context(), "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	c := &api{t: t, base: gw.URL, key: key, hc: &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}}
	rt, err := runtime.NewLocal(filepath.Join(dir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	rt.AgentBinary = agent
	n := node.New(node.Config{
		ID: "node1", Runtime: rt, TokenPath: filepath.Join(dir, "node-token"),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { n.Close() })
	if err := n.Join(t.Context(), node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}); err != nil {
		t.Fatal(err)
	}

	ended, alive := createSandbox(t, c), createSandbox(t, c)
	path := "/v1/sandboxes/" + ended
	want := "sandbox " + ended + " was lost: it stopped by itself"
	// The call that ends it learns so too, unless its answer had begun.
	code, body := c.doBody("POST", path+"/exec", proto.ExecRequest{Shell: "kill -9 $PPID; sleep 5"})
	if code != http.StatusOK && (code != http.StatusGone || !strings.Contains(string(body), want)) {
		t.Errorf("the call that ended it: %d %s", code, body)
	}
	if code, body = c.doBody("POST", path+"/exec", proto.ExecRequest{Shell: "true"}); code != http.StatusGone || !strings.Contains(string(body), want) {
		t.Errorf("the next call: %d %s, want 410 %s", code, body, want)
	}
	waitFor(t, 15*time.Second, "lost", func() bool { return stateOf(t, c, ended) == "lost" })
	var sb proto.Sandbox
	c.do("GET", path, nil, &sb)
	if sb.StateReason != "it stopped by itself" {
		t.Errorf("state_reason = %q", sb.StateReason)
	}
	if code, body = c.doBody("POST", path+"/exec", proto.ExecRequest{Shell: "true"}); code != http.StatusGone || !strings.Contains(string(body), want) {
		t.Errorf("once it is lost: %d %s, want 410 %s", code, body, want)
	}

	createSandbox(t, c) // it is out of the quota
	if st := stateOf(t, c, alive); st != proto.StateRunning {
		t.Errorf("the other sandbox is %q", st)
	}
	if code := c.do("DELETE", path, nil, nil); code != http.StatusNoContent {
		t.Errorf("delete: %d, want 204", code)
	}
}

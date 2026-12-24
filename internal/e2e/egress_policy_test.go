package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// egressStatus is what a sandbox gets for u through its own egress proxy.
func egressStatus(t *testing.T, c *api, id, u string) int {
	t.Helper()
	res, err := c.sandbox(id).Exec(context.Background(), proto.ExecRequest{Shell: `printf %s "$HTTP_PROXY"`})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := url.Parse(res.Stdout)
	if err != nil || proxy.Host == "" {
		t.Fatalf("HTTP_PROXY = %q", res.Stdout)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := hc.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// block_private is on unless the policy says false, and the difference between
// "false" and "not said" survives every way a policy travels: create, fork on
// the same node and on another one, live update, hibernation.
func TestBlockPrivateIsOnUnlessThePolicySaysNo(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	policy := func(block any) map[string]any {
		p := map[string]any{"allow_domains": []string{"127.0.0.1"}}
		if block != nil {
			p["block_private"] = block
		}
		return p
	}
	cases := []struct {
		block any
		want  int
	}{{nil, 403}, {true, 403}, {false, 200}}

	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{{"node1", 2, true}, {"node2", 0, true}})
	c := env.api
	for _, tc := range cases {
		var sb, near, far proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", map[string]any{"egress": policy(tc.block)}, &sb); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		for _, child := range []*proto.Sandbox{&near, &far} {
			if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", nil, child); code != http.StatusCreated {
				t.Fatalf("fork: %d", code)
			}
		}
		if near.NodeID == far.NodeID {
			t.Fatalf("both forks are on %s", near.NodeID)
		}
		for name, id := range map[string]string{"created": sb.ID, "fork": near.ID, "fork on another node": far.ID} {
			if got := egressStatus(t, c, id, up.URL); got != tc.want {
				t.Errorf("block_private %v, %s: %d, want %d", tc.block, name, got, tc.want)
			}
		}
		// The update replaces the policy whole.
		for _, next := range cases {
			if code := c.do("PUT", "/v1/sandboxes/"+sb.ID+"/egress", policy(next.block), nil); code != http.StatusNoContent {
				t.Fatalf("update: %d", code)
			}
			if got := egressStatus(t, c, sb.ID, up.URL); got != next.want {
				t.Errorf("updated to block_private %v: %d, want %d", next.block, got, next.want)
			}
		}
		for _, id := range []string{sb.ID, near.ID, far.ID} {
			c.do("DELETE", "/v1/sandboxes/"+id, nil, nil)
		}
	}

	_, c = start(t, app.Config{IdleTimeout: 50 * time.Millisecond, HibernateAfter: 50 * time.Millisecond, TickInterval: 10 * time.Millisecond})
	for _, tc := range cases {
		var sb proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", map[string]any{"egress": policy(tc.block)}, &sb); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		waitState(t, c, sb.ID, proto.StateHibernated, 5*time.Second)
		if got := egressStatus(t, c, sb.ID, up.URL); got != tc.want {
			t.Errorf("block_private %v, after hibernation: %d, want %d", tc.block, got, tc.want)
		}
	}
}

// A credential's allow_http is kept on every way a policy travels; without it
// the sandbox's plain request is refused and never reaches the host.
func TestCredentialAllowHTTPTravels(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-Key") != "host-value" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer up.Close()
	policy := func(allow bool) map[string]any {
		cred := map[string]any{"domain": "127.0.0.1", "header": "X-Key", "value": "host-value"}
		if allow {
			cred["allow_http"] = true
		}
		return map[string]any{"allow_domains": []string{"127.0.0.1"}, "block_private": false, "credentials": []any{cred}}
	}
	_, c := start(t, app.Config{IdleTimeout: 50 * time.Millisecond, HibernateAfter: 50 * time.Millisecond, TickInterval: 10 * time.Millisecond})
	for allow, want := range map[bool]int{false: http.StatusForbidden, true: http.StatusOK} {
		hits.Store(0)
		var sb, child proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", map[string]any{"egress": policy(!allow)}, &sb); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		if code := c.do("PUT", "/v1/sandboxes/"+sb.ID+"/egress", policy(allow), nil); code != http.StatusNoContent {
			t.Fatalf("update: %d", code)
		}
		if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", nil, &child); code != http.StatusCreated {
			t.Fatalf("fork: %d", code)
		}
		for _, id := range []string{sb.ID, child.ID} {
			waitState(t, c, id, proto.StateHibernated, 5*time.Second)
			if got := egressStatus(t, c, id, up.URL); got != want {
				t.Errorf("allow_http %v: %d, want %d", allow, got, want)
			}
		}
		if !allow && hits.Load() != 0 {
			t.Error("a refused request reached the host")
		}
	}
}

// --egress-allow-private belongs to a machine: it decides for the policies
// that don't say block_private, on that node only.
func TestEgressAllowPrivateIsPerNode(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	policy := func(block *bool) *proto.EgressPolicy {
		return &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: block}
	}
	yes := true
	check := func(c *api, node string, open bool) {
		t.Helper()
		unsaid := http.StatusForbidden
		if open {
			unsaid = http.StatusOK
		}
		for name, tc := range map[string]struct {
			policy *proto.EgressPolicy
			want   int
		}{
			"server default": {nil, unsaid},
			"not said":       {policy(nil), unsaid},
			"true":           {policy(&yes), http.StatusForbidden},
			"false":          {policy(new(bool)), http.StatusOK},
		} {
			var sb proto.Sandbox
			if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Egress: tc.policy}, &sb); code != http.StatusCreated {
				t.Fatalf("%s: create: %d", node, code)
			}
			if got := egressStatus(t, c, sb.ID, up.URL); got != tc.want {
				t.Errorf("%s, block_private %s: %d, want %d", node, name, got, tc.want)
			}
			c.do("DELETE", "/v1/sandboxes/"+sb.ID, nil, nil)
		}
	}
	for _, open := range []bool{false, true} {
		_, c := start(t, app.Config{DefaultEgress: policy(nil), EgressAllowPrivate: open})
		check(c, "server", open)

		gw := plainGateway(t, app.Config{DataDir: shortTemp(t), Store: "memory", Domain: "safepit-test.local", DefaultEgress: policy(nil)})
		key, err := gw.Gateway.CreateAPIKey(t.Context(), "o1", "test")
		if err != nil {
			t.Fatal(err)
		}
		n, err := app.Start(t.Context(), app.Config{
			Role: "node", Runtime: "local", DataDir: shortTemp(t), NodeID: "node1",
			GatewayURL: gw.URL, JoinToken: gw.JoinToken, EgressAllowPrivate: open,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Close() })
		check(&api{t: t, base: gw.URL, key: key, hc: &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}}, "joined node", open)
	}
}

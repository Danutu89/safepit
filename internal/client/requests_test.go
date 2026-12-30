package client

import (
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// only leaves out what a call returns besides its error.
func only[T any](_ T, err error) error { return err }

// What each call asks the gateway for. An id stays one part of the path
// whatever is in it.
func TestRequestsOfTheCalls(t *testing.T) {
	c, last := answerWith(t, 200, nil, `{"id":"x"}`)
	lists, lastList := answerWith(t, 200, nil, `[]`)
	ctx := t.Context()
	const sb, esc = "s/b", "/v1/sandboxes/s%2Fb"
	for want, err := range map[string]func() error{
		"POST /v1/access-requests/a%2F1/approve ": func() error { return only(c.ApproveAccess(ctx, "a/1")) },
		"POST /v1/access-requests/a%2F1/deny ":    func() error { return only(c.DenyAccess(ctx, "a/1")) },

		"POST /v1/auth-profiles/codex/login-sandbox ":                 func() error { return only(c.StartAgentLogin(ctx, "codex")) },
		`POST /v1/auth-profiles/codex/commit {"sandbox_id":"s/b"}`:    func() error { return c.CommitAgentLogin(ctx, "codex", sb) },
		`PUT /v1/auth-profiles/claude {"setup_token":"for-the-test"}`: func() error { return c.SetAgentToken(ctx, "claude", "for-the-test") },
		"DELETE /v1/auth-profiles/codex ":                             func() error { return only(c.DeleteAgentLogin(ctx, "codex", false)) },
		"DELETE /v1/auth-profiles/codex?force=true ":                  func() error { return only(c.DeleteAgentLogin(ctx, "codex", true)) },

		"POST " + esc + `/rebuild {"keep":["/opt"]}`:         func() error { return only(c.RebuildSandbox(ctx, sb, proto.RebuildRequest{Keep: []string{"/opt"}})) },
		"POST " + esc + "/wake ":                             func() error { return c.Wake(ctx, sb) },
		"POST " + esc + "/pause ":                            func() error { return only(c.Pause(ctx, sb)) },
		"POST " + esc + "/resume ":                           func() error { return only(c.Resume(ctx, sb)) },
		"PATCH " + esc + ` {"vcpus":2,"restart":true}`:       func() error { return only(c.ResizeSandbox(ctx, sb, proto.ResizeRequest{VCPUs: 2, Restart: true})) },
		"DELETE " + esc + "/desktop/stream ":                 func() error { return c.RevokeDesktopStreams(ctx, sb) },
		"GET " + esc + "/history/e%2F1/output ":              func() error { return only(c.ExecOutput(ctx, sb, "e/1")) },
		"POST " + esc + "/procs/41/kill ":                    func() error { return only(c.KillProcess(ctx, sb, 41)) },
		"GET /v1/me ":                                        func() error { return only(c.Me(ctx)) },
		"POST " + esc + `/snapshots {"name":"n"}`:            func() error { return only(c.SaveSnapshot(ctx, sb, proto.SaveSnapshotRequest{Name: "n"})) },
		"POST " + esc + `/restore {"snapshot":"n"}`:          func() error { return only(c.RestoreSandbox(ctx, sb, "n")) },
		"DELETE /v1/snapshots/n%2F1 ":                        func() error { return c.DeleteSnapshot(ctx, "n/1") },
		`POST /v1/snapshots/import {"image":"i","name":"n"}`: func() error { return only(c.ImportSnapshot(ctx, proto.ImportSnapshotRequest{Image: "i", Name: "n"})) },

		"DELETE /v1/webhooks/w%2F1 ":                      func() error { return c.DeleteWebhook(ctx, "w/1") },
		"POST /v1/webhooks/w%2F1/rotate ":                 func() error { return only(c.RotateWebhook(ctx, "w/1")) },
		"POST /v1/webhooks/w%2F1/test ":                   func() error { return only(c.TestWebhook(ctx, "w/1")) },
		"POST /v1/webhooks/w%2F1/deliveries/d%2F1/retry ": func() error { return only(c.RetryDelivery(ctx, "w/1", "d/1")) },
	} {
		if err := err(); err != nil {
			t.Errorf("%s: %v", want, err)
		}
		if m, p, b := last(); m+" "+p+" "+b != want {
			t.Errorf("sent %s %s %s, want %s", m, p, b, want)
		}
	}
	for want, call := range map[string]func() error{
		esc + "/egress/blocked":                       func() error { return only(lists.EgressBlocked(ctx, sb, 0)) },
		esc + "/egress/blocked?within_ms=1500":        func() error { return only(lists.EgressBlocked(ctx, sb, 1500*time.Millisecond)) },
		"/v1/access-requests":                         func() error { return only(lists.ListAccessRequests(ctx, "", "")) },
		"/v1/access-requests?sandbox=a%26b&state=new": func() error { return only(lists.ListAccessRequests(ctx, "new", "a&b")) },
		esc + "/history":                              func() error { return only(lists.ExecHistory(ctx, sb)) },
		esc + "/procs":                                func() error { return only(lists.ListProcesses(ctx, sb)) },
		"/v1/templates":                               func() error { return only(lists.ListTemplates(ctx)) },
		"/v1/snapshots":                               func() error { return only(lists.ListSnapshots(ctx)) },
		"/v1/snapshots/n%2F1/files?path=%2Fa+b":       func() error { return only(lists.SnapshotFiles(ctx, "n/1", "/a b")) },
		"/v1/webhooks":                                func() error { return only(lists.ListWebhooks(ctx)) },
		"/v1/webhooks/w%2F1/deliveries?limit=5":       func() error { return only(lists.ListDeliveries(ctx, "w/1", 5)) },
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", want, err)
		}
		if m, p, b := lastList(); m != "GET" || p != want || b != "" {
			t.Errorf("sent %s %s %s, want GET %s", m, p, b, want)
		}
	}
}

// Whoever lists by metadata may delete what comes back: an older gateway, which
// answers with everything, must not add to it.
func TestListByMetadataOfAnOlderGateway(t *testing.T) {
	c, last := answerWith(t, 200, nil, `[{"id":"mine","metadata":{"job":"1","x":"y"}},{"id":"other","metadata":{"job":"2"}},{"id":"none"}]`)
	list, err := c.ListSandboxesWith(t.Context(), map[string]string{"job": "1"})
	if err != nil || len(list) != 1 || list[0].ID != "mine" {
		t.Errorf("%+v, %v", list, err)
	}
	if _, p, _ := last(); p != "/v1/sandboxes?meta=job%3D1" {
		t.Errorf("asked for %s", p)
	}
}

// The parts of a log follow one another until its end.
func TestProcessLogParts(t *testing.T) {
	for _, tc := range []struct {
		from, end, body string
		next            int64
		more            bool
	}{{"10", "20", "hello", 15, true}, {"15", "20", "world", 20, false}, {"20", "30", "", 20, false}} {
		h := http.Header{}
		h.Set(proto.HeaderLogOffset, tc.from)
		h.Set(proto.HeaderLogEnd, tc.end)
		c, last := answerWith(t, 200, h, tc.body)
		part, next, more, err := c.ProcessLog(t.Context(), "sb", 7, 10)
		if err != nil || !slices.Equal(part, []byte(tc.body)) || next != tc.next || more != tc.more {
			t.Errorf("from %s of %s: %q, %d, %v, %v", tc.from, tc.end, part, next, more, err)
		}
		if _, p, _ := last(); p != "/v1/sandboxes/sb/procs/7/log?offset=10" {
			t.Errorf("asked for %s", p)
		}
	}
}

// The key of the client opens the MCP endpoint when only the method is refused.
func TestCheckMCP(t *testing.T) {
	for status, opens := range map[int]bool{405: true, 401: false, 404: false, 200: false} {
		c, last := answerWith(t, status, nil, `{"error":"x"}`)
		if err := c.CheckMCP(t.Context(), "s/b"); (err == nil) != opens {
			t.Errorf("HTTP %d: %v", status, err)
		}
		if _, p, _ := last(); p != "/mcp/s%2Fb" {
			t.Errorf("asked for %s", p)
		}
	}
}

// Requests side by side use their connections again, and a client that was given
// is used as it is.
func TestConnectionsAreKept(t *testing.T) {
	var conns atomic.Int32
	var mu sync.Mutex
	all := sync.NewCond(&mu)
	here := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		here++
		round := (here - 1) / DefaultParallel
		all.Broadcast()
		for here < (round+1)*DefaultParallel {
			all.Wait()
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		var wg sync.WaitGroup
		for range DefaultParallel {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.WriteFile(t.Context(), "sb1", "/f", nil, 0); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
	// One may still be on its way back when the next round begins.
	if n := conns.Load(); n > 2*DefaultParallel {
		t.Errorf("%d connections for rounds of %d requests", n, DefaultParallel)
	}

	tr := &http.Transport{}
	if c, err = New(Config{HTTPClient: &http.Client{Transport: tr}, Parallel: 3}); err != nil {
		t.Fatal(err)
	}
	if c.hc.Transport != tr || tr.MaxIdleConnsPerHost != 0 || c.Parallel() != 3 {
		t.Errorf("another transport, or one that was changed; %d requests at once", c.Parallel())
	}
}

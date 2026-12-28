package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// slowWake is the local runtime with a resume and a restore as slow as those
// of a VM: the local one takes a signal, which hides what a wake costs.
type slowWake struct {
	*runtime.Local
	delay time.Duration
}

func (s *slowWake) Resume(ctx context.Context, id string) error {
	time.Sleep(s.delay)
	return s.Local.Resume(ctx, id)
}

func (s *slowWake) Restore(ctx context.Context, spec runtime.Spec, st snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	time.Sleep(s.delay)
	return s.Local.Restore(ctx, spec, st, m)
}

// wakeDelay is how long slowWake takes to wake a sandbox.
const wakeDelay = 300 * time.Millisecond

// startSlowWake is a gateway and a node on slowWake that pauses what is idle
// for idle, and hibernates what is paused for hibernate (0 = never).
func startSlowWake(t *testing.T, idle, hibernate time.Duration) *api {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw, err := gateway.New(gateway.Config{Store: store.NewMemory(), Domain: "safepit-test.local", JoinToken: "join-wake-test", WebhooksAnywhere: true, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	gws := httptest.NewServer(gw.Handler())
	local, err := runtime.NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	snaps, err := snapshot.NewDisk(dir + "/snapshots")
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{
		ID: "n1", Runtime: &slowWake{local, wakeDelay}, Snapshots: snaps, StateDir: dir, SnapshotsPrivate: true,
		IdleTimeout: idle, HibernateAfter: hibernate, TickInterval: 20 * time.Millisecond, Logger: quiet,
	})
	ts := httptest.NewServer(n.Handler())
	t.Cleanup(func() {
		cancel()
		ts.Close()
		n.Close()
		gws.Close()
		gw.Close()
	})
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: gws.URL, JoinToken: "join-wake-test", AdvertiseURL: ts.URL}); err != nil {
		t.Fatal(err)
	}
	go n.Run(ctx)
	key, err := gw.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	return &api{t: t, base: gws.URL, key: key, hc: &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}}
}

// firstCall measures, rounds times, how long the first call to a sandbox that
// has gone to state takes; before is what the client does in the time the
// model needs to write the call (think).
func firstCall(t *testing.T, c *api, id, state string, rounds int, before func(), call func()) time.Duration {
	t.Helper()
	var took []time.Duration
	for range rounds {
		waitState(t, c, id, state, 10*time.Second)
		before()
		time.Sleep(wakeDelay + 200*time.Millisecond) // the model at work
		begin := time.Now()
		call()
		took = append(took, time.Since(begin))
	}
	slices.Sort(took)
	return took[len(took)/2]
}

// The first command after a wake ahead doesn't wait for the wake: it went on
// while the model was writing it. The medians are the measure of the PR.
func TestFirstCommandAfterAWakeAhead(t *testing.T) {
	if testing.Short() {
		t.Skip("measures seconds of waking")
	}
	const rounds = 3
	ctx := context.Background()
	nothing := func() {}
	check := func(name string, without, with time.Duration) {
		t.Helper()
		t.Logf("%s: first call %v without a wake ahead, %v with one (resume takes %v)", name, without.Round(time.Millisecond), with.Round(time.Millisecond), wakeDelay)
		if without < wakeDelay {
			t.Errorf("%s: %v without a wake ahead, under the %v of the wake itself", name, without, wakeDelay)
		}
		if with > wakeDelay/2 {
			t.Errorf("%s: %v with a wake ahead: the call still waited for the wake", name, with)
		}
	}

	t.Run("paused for being idle", func(t *testing.T) {
		c := startSlowWake(t, time.Second, 0) // longer than the model takes
		var sb proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		g := c.sandbox(sb.ID)
		exec := func() {
			if res, err := g.Exec(ctx, proto.ExecRequest{Cmd: []string{"true"}}); err != nil || res.ExitCode != 0 {
				t.Fatalf("exec: %+v %v", res, err)
			}
		}
		wake := func() {
			if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/wake", nil, nil); code != http.StatusAccepted {
				t.Fatalf("wake: %d", code)
			}
		}
		check("POST /wake", firstCall(t, c, sb.ID, proto.StatePaused, rounds, nothing, exec), firstCall(t, c, sb.ID, proto.StatePaused, rounds, wake, exec))

		tool := func() {
			res := c.mcp(sb.ID, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"command": "true"}})
			if res["isError"] == true {
				t.Fatalf("exec: %v", res)
			}
		}
		session := func() { c.mcp(sb.ID, "initialize", map[string]any{"protocolVersion": "2025-06-18"}) }
		check("MCP initialize", firstCall(t, c, sb.ID, proto.StatePaused, rounds, nothing, tool), firstCall(t, c, sb.ID, proto.StatePaused, rounds, session, tool))

		// Listing the tools is no session: it wakes nothing.
		waitState(t, c, sb.ID, proto.StatePaused, 10*time.Second)
		c.mcp(sb.ID, "tools/list", nil)
		time.Sleep(wakeDelay + 200*time.Millisecond)
		var st proto.Sandbox
		if c.do("GET", "/v1/sandboxes/"+sb.ID, nil, &st); st.State != proto.StatePaused {
			t.Errorf("after tools/list: %s", st.State)
		}
	})

	t.Run("hibernated", func(t *testing.T) {
		c := startSlowWake(t, time.Second, 200*time.Millisecond)
		var sb proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		g := c.sandbox(sb.ID)
		exec := func() {
			if res, err := g.Exec(ctx, proto.ExecRequest{Cmd: []string{"true"}}); err != nil || res.ExitCode != 0 {
				t.Fatalf("exec: %+v %v", res, err)
			}
		}
		wake := func() {
			if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/wake", nil, nil); code != http.StatusAccepted {
				t.Fatalf("wake: %d", code)
			}
		}
		// An MCP session leaves it on disk.
		waitState(t, c, sb.ID, proto.StateHibernated, 10*time.Second)
		c.mcp(sb.ID, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
		time.Sleep(wakeDelay + 200*time.Millisecond)
		var st proto.Sandbox
		if c.do("GET", "/v1/sandboxes/"+sb.ID, nil, &st); st.State != proto.StateHibernated {
			t.Errorf("after initialize: %s", st.State)
		}
		check("POST /wake", firstCall(t, c, sb.ID, proto.StateHibernated, rounds, nothing, exec), firstCall(t, c, sb.ID, proto.StateHibernated, rounds, wake, exec))
	})
}

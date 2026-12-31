package e2e

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// wiretap is what a customer's machine is connected through: it keeps every byte
// that comes from the gateway. The tunnels are not encrypted here, so nothing
// that reaches the machine is missing.
type wiretap struct {
	ln net.Listener
	mu sync.Mutex
	in bytes.Buffer
}

func newWiretap(t *testing.T, target string) *wiretap {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	w := &wiretap{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				d, err := net.Dial("tcp", strings.TrimPrefix(target, "http://"))
				if err != nil {
					return
				}
				defer d.Close()
				go func() { io.Copy(d, c); d.Close() }()
				io.Copy(io.MultiWriter(w, c), d)
			}()
		}
	}()
	return w
}

func (w *wiretap) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.in.Write(b)
}

func (w *wiretap) heard(what string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Contains(w.in.Bytes(), []byte(what))
}

// A customer joins a machine to a server with two replicas. Its sandboxes run
// there, through either replica, and nothing of anybody else ever gets to it.
func TestOwnNodeWithTwoReplicas(t *testing.T) {
	for name, opts := range map[string]haOpts{"on one host": {}, "on two hosts": {network: true}} {
		t.Run(name, func(t *testing.T) { testOwnNode(t, startHA(t, opts)) })
	}
}

func testOwnNode(t *testing.T, env *haEnv) {
	ctx, st := env.ctx, env.a.Store
	const joinToken = store.OwnJoinTokenPrefix + "customer"
	if err := st.(store.JoinTokenStore).CreateJoinToken(ctx, store.JoinToken{ID: "jt_own", OwnerID: "cust", TokenHash: store.HashJoinToken(joinToken), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	tap := newWiretap(t, env.a.URL)
	rt, err := runtime.NewLocal(filepath.Join(env.dir, "own-runtime"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(env.dir, "own-snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	own := node.New(node.Config{ID: "own1", Runtime: rt, Snapshots: snaps, SnapshotsShared: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	nodeCtx, stop := context.WithCancel(ctx)
	t.Cleanup(func() { stop(); own.Close() })
	if err := own.Join(nodeCtx, node.JoinConfig{GatewayURL: "http://" + tap.ln.Addr().String(), JoinToken: joinToken}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "the tunnels of the customer's node", func() bool {
		since := time.Now().UTC().Add(-10 * time.Second)
		routes, err := st.(store.NodeRouteStore).ListNodeRoutes(ctx, "own1", "", since, since)
		return err == nil && len(routes) == 1
	})
	if n, err := st.GetNode(ctx, "own1"); err != nil || n.OwnerID != "cust" || n.SnapshotsShared {
		t.Fatalf("%+v %v", n, err)
	}
	key, err := env.a.Gateway.CreateAPIKey(ctx, "cust", "test")
	if err != nil {
		t.Fatal(err)
	}
	client := func(like *api) *api { return &api{t: t, base: like.base, key: key, hc: like.hc} }
	custA, custB := client(env.apiA), client(env.apiB)
	nodeOf := func(id string) string {
		t.Helper()
		sb, err := st.GetSandbox(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return sb.NodeID
	}

	// Somebody else does all there is, through both replicas.
	const secret = "of-somebody-else"
	theirs := map[string]bool{}
	saw := func(sbs ...proto.Sandbox) {
		t.Helper()
		for _, sb := range sbs {
			theirs[sb.ID] = true
			if n := nodeOf(sb.ID); n != "node1" {
				t.Errorf("%s is on %s", sb.ID, n)
			}
		}
	}
	other := []*api{env.apiA, env.apiB}
	create := proto.CreateSandboxRequest{Env: map[string]string{"KEY": secret}}
	var first proto.Sandbox
	for i, c := range other {
		var sb, fork, from proto.Sandbox
		var many []proto.Sandbox
		c.want(http.StatusCreated, "POST", "/v1/sandboxes", create, &sb)
		c.write(sb.ID, "f.txt", secret)
		c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{}, &fork)
		c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{Count: 2, Elsewhere: proto.ForkElsewhere}, &many)
		name := []string{"snap-a", "snap-b"}[i]
		c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshots", proto.SaveSnapshotRequest{Name: name}, nil)
		c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: name}, &from)
		if got := c.read(from.ID, "f.txt"); got != secret {
			t.Errorf("from the snapshot: %q", got)
		}
		c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/pause", nil, nil)
		c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/resume", nil, nil)
		c.shell(sb.ID, "echo awake")
		c.want(http.StatusConflict, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Placement: proto.PlacementOwn}, nil)
		saw(append(many, sb, fork, from)...)
		first = sb
	}
	ownerStore := st.(store.OwnerStore)
	limit := func(n int) {
		t.Helper()
		if _, err := ownerStore.SetOwner(ctx, "o1", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: &n}}); err != nil {
			t.Fatal(err)
		}
	}
	limit(1)
	create.QueueSec = 60
	var queued proto.Sandbox
	env.apiB.want(http.StatusCreated, "POST", "/v1/sandboxes", create, &queued)
	limit(100)
	waitFor(t, 20*time.Second, "the one from the queue", func() bool {
		sb, err := st.GetSandbox(ctx, queued.ID)
		return err == nil && sb.State == proto.StateRunning
	})
	saw(queued)

	// With no place on the server they wait or fail. The machine has room.
	if err := st.SetNodeCordoned(ctx, "node1", true); err != nil {
		t.Fatal(err)
	}
	create.QueueSec = 0
	for _, c := range other {
		c.want(http.StatusServiceUnavailable, "POST", "/v1/sandboxes", create, nil)
		c.want(http.StatusConflict, "POST", "/v1/sandboxes/"+first.ID+"/fork", proto.ForkRequest{}, nil)
	}

	// The customer's own run there, also while the server has no place.
	const ownSecret = "of-the-customer"
	var mine []proto.Sandbox
	for _, c := range []*api{custA, custB} {
		var sb, fork, from proto.Sandbox
		c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Env: map[string]string{"KEY": ownSecret}}, &sb)
		if got := c.shell(sb.ID, "echo $KEY"); strings.TrimSpace(got) != ownSecret {
			t.Errorf("%q", got)
		}
		c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{}, &fork)
		name := "s-" + sb.ID
		c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshots", proto.SaveSnapshotRequest{Name: name}, nil)
		c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: name}, &from)
		c.want(http.StatusConflict, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: name, Placement: proto.PlacementShared}, nil)
		c.want(http.StatusServiceUnavailable, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Placement: proto.PlacementShared}, nil)
		c.want(http.StatusNotFound, "GET", "/v1/sandboxes/"+first.ID, nil, nil)
		mine = append(mine, sb, fork, from)
	}
	for _, sb := range mine {
		if n := nodeOf(sb.ID); n != "own1" {
			t.Errorf("the customer's %s is on %s", sb.ID, n)
		}
		if !tap.heard(sb.ID) {
			t.Errorf("the wiretap missed %s: it proves nothing", sb.ID)
		}
	}
	if err := st.SetNodeCordoned(ctx, "node1", false); err != nil {
		t.Fatal(err)
	}
	var shared proto.Sandbox
	custB.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Placement: proto.PlacementShared}, &shared)
	if n := nodeOf(shared.ID); n != "node1" {
		t.Errorf("shared is on %s", n)
	}

	if !tap.heard(ownSecret) {
		t.Error("the wiretap missed what the customer sent: it proves nothing")
	}
	if tap.heard(secret) {
		t.Error("the customer's machine got the secret of somebody else")
	}
	for id := range theirs {
		if tap.heard(id) {
			t.Errorf("the customer's machine heard of %s", id)
		}
	}
	for _, what := range []string{key, env.key, env.a.JoinToken} {
		if tap.heard(what) {
			t.Error("the customer's machine got a key of the API, or the join token of the server")
		}
	}

	// Under own_nodes_rate all of it still works, as fast as that lets it.
	const rate = 8_000_000
	if _, err := ownerStore.SetOwner(ctx, "cust", store.OwnerChange{Limits: &store.OwnerLimits{OwnNodesRate: &proto.EgressRate{BytesPerSec: rate}}}); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("0123456789abcdef", 250_000) // 4 MB, there and back
	for _, c := range []*api{custA, custB} {
		id := mine[0].ID
		waitFor(t, 30*time.Second, "the limit", func() bool {
			began := time.Now()
			c.write(id, "big.txt", text)
			if c.read(id, "big.txt") != text {
				t.Error("another file came back")
			}
			return time.Since(began) > time.Duration(2*len(text)-rate/4)*time.Second/rate
		})
		ptyRoundTrip(t, c, id)
		if got := c.shell(id, "wc -c < big.txt"); strings.TrimSpace(got) != "4000000" {
			t.Errorf("%q", got)
		}
	}
}

// The machine of a customer is rebooted: all sandboxes on it sleep on its own
// disk before, and wake after it, with what ran in them.
func TestOwnNodeSleepsForAReboot(t *testing.T) {
	env := startHA(t, haOpts{})
	ctx, st := env.ctx, env.a.Store
	const joinToken = store.OwnJoinTokenPrefix + "customer"
	if err := st.(store.JoinTokenStore).CreateJoinToken(ctx, store.JoinToken{ID: "jt_own", OwnerID: "cust", TokenHash: store.HashJoinToken(joinToken), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(env.dir, "own-snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	boot := func() (off func()) {
		t.Helper()
		rt, err := runtime.NewLocal(filepath.Join(env.dir, "own-runtime"))
		if err != nil {
			t.Fatal(err)
		}
		n := node.New(node.Config{ID: "own1", Runtime: rt, Snapshots: snaps, StateDir: filepath.Join(env.dir, "own-state"), TokenPath: filepath.Join(env.dir, "own-token"),
			HibernateAfter: time.Hour, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		nodeCtx, stop := context.WithCancel(ctx)
		var once sync.Once
		off = func() { once.Do(func() { stop(); n.Close() }) }
		t.Cleanup(off)
		if err := n.Join(nodeCtx, node.JoinConfig{GatewayURL: env.a.URL, JoinToken: joinToken}); err != nil {
			t.Fatal(err)
		}
		return off
	}
	sleep := func() *proto.NodeSleep {
		n, err := st.GetNode(ctx, "own1")
		if err != nil {
			t.Fatal(err)
		}
		return gateway.SleepOf(n)
	}
	off := boot()
	key, err := env.a.Gateway.CreateAPIKey(ctx, "cust", "test")
	if err != nil {
		t.Fatal(err)
	}
	c := &api{t: t, base: env.apiB.base, key: key, hc: env.apiB.hc}
	var ids []string
	waitFor(t, 10*time.Second, "the node", func() bool {
		var sb proto.Sandbox
		if c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Placement: proto.PlacementOwn}, &sb) != http.StatusCreated {
			return false
		}
		c.write(sb.ID, "f.txt", sb.ID)
		ids = append(ids, sb.ID)
		return len(ids) == 3
	})

	if err := gateway.SleepAll(ctx, st, "own1", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "all to sleep", func() bool { z := sleep(); return z != nil && z.State == proto.NodeSleepAsleep })
	c.want(http.StatusServiceUnavailable, "POST", "/v1/sandboxes/"+ids[0]+"/exec", proto.ExecRequest{Shell: "true"}, nil)
	c.want(http.StatusServiceUnavailable, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, nil)
	for _, id := range ids {
		if sb, err := st.GetSandbox(ctx, id); err != nil || sb.State != proto.StateHibernated || sb.NodeID != "own1" {
			t.Errorf("%+v %v", sb, err)
		}
		if _, err := os.Stat(filepath.Join(env.dir, "own-snapshots", "sandboxes", id)); err != nil {
			t.Errorf("it doesn't sleep on the customer's own disk: %v", err)
		}
	}

	off()
	boot()
	waitFor(t, 30*time.Second, "the node again", func() bool { return sleep() == nil })
	for _, id := range ids {
		if got := c.read(id, "f.txt"); got != id {
			t.Errorf("%s has %q", id, got)
		}
	}
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, nil)
}

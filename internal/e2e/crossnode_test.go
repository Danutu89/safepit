package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

type multiNodeEnv struct {
	gw          *gateway.Server
	gws         *httptest.Server
	api         *api
	store       store.Store
	cancel      context.CancelFunc
	snapshotDir string
	nodeServers []*httptest.Server
}

func startMultiNode(t *testing.T, nodes []struct {
	id       string
	capacity int
	shared   bool
}, runtimeFor ...func() runtime.Runtime) *multiNodeEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st := store.NewMemory()
	gw, err := gateway.New(gateway.Config{
		Store:     st,
		Domain:    "safepit-test.local",
		PublicURL: "http://gw.safepit-test.local",
		JoinToken: "jointoken",
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	gws := httptest.NewServer(gw.Handler())
	sharedDir := t.TempDir()
	type started struct {
		n  *node.Node
		ts *httptest.Server
	}
	var running []started
	var nodeServers []*httptest.Server
	for i, cfg := range nodes {
		var rt runtime.Runtime
		var err error
		if i < len(runtimeFor) && runtimeFor[i] != nil {
			rt = runtimeFor[i]()
		} else {
			rt, err = runtime.NewLocal("")
			if err != nil {
				t.Fatal(err)
			}
		}
		snaps, err := snapshot.NewDisk(sharedDir) // the shared directory stands in for S3 in tests
		if err != nil {
			t.Fatal(err)
		}
		n := node.New(node.Config{
			ID:              cfg.id,
			Runtime:         rt,
			Snapshots:       snaps,
			Capacity:        cfg.capacity,
			SnapshotsShared: cfg.shared,
			Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		ts := httptest.NewServer(n.Handler())
		running = append(running, started{n: n, ts: ts})
		nodeServers = append(nodeServers, ts)
		if err := n.Join(ctx, node.JoinConfig{
			GatewayURL:   gws.URL,
			JoinToken:    "jointoken",
			AdvertiseURL: ts.URL,
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cancel()
		for _, r := range running {
			r.ts.Close()
			r.n.Close()
		}
		gws.Close()
		gw.Close()
	})
	key, err := gw.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}
	return &multiNodeEnv{
		gw: gw, gws: gws, store: st, cancel: cancel,
		snapshotDir: sharedDir, nodeServers: nodeServers,
		api: &api{t: t, base: gws.URL, key: key, hc: hc},
	}
}

func (a *api) doBody(method, path string, in any) (int, []byte) {
	a.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, a.base+path, body)
	req.Header.Set("Authorization", "Bearer "+a.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestCrossNodeFork(t *testing.T) {
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{
		{"node1", 1, true},
		{"node2", 2, true},
	})
	c := env.api
	ctx := context.Background()

	var parent proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &parent); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if parent.NodeID != "node1" {
		t.Fatalf("parent scheduled on %q, want node1", parent.NodeID)
	}
	g := c.sandbox(parent.ID)
	if err := g.WriteFile(ctx, "/data.txt", []byte("cross-node-parent")); err != nil {
		t.Fatal(err)
	}

	// node1 is at capacity (1/1): the fork must land on node2, sharing the
	// snapshot store, and see the parent's files.
	var child proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes/"+parent.ID+"/fork", nil, &child); code != http.StatusCreated {
		t.Fatalf("fork: %d", code)
	}
	if child.NodeID != "node2" {
		t.Fatalf("child node_id = %q, want node2", child.NodeID)
	}
	if child.State != proto.StateRunning {
		t.Fatalf("child state = %q", child.State)
	}
	gc := c.sandbox(child.ID)
	data, err := gc.ReadFile(ctx, "/data.txt")
	if err != nil || string(data) != "cross-node-parent" {
		t.Fatalf("child file: %q %v", data, err)
	}
	res, err := gc.Exec(ctx, proto.ExecRequest{Shell: "printf %s \"$SAFEPIT_SANDBOX_ID\""})
	if err != nil || res.Stdout != child.ID {
		t.Fatalf("child sandbox id env: %q %v", res.Stdout, err)
	}
	// The parent is untouched and still on node1.
	if data, _ := g.ReadFile(ctx, "/data.txt"); string(data) != "cross-node-parent" {
		t.Fatalf("parent file changed: %q", data)
	}
	// A second fork: node1 full, node2 has capacity for another.
	var child2 proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes/"+parent.ID+"/fork", nil, &child2); code != http.StatusCreated || child2.NodeID != "node2" {
		t.Fatalf("second fork: %d node=%q", code, child2.NodeID)
	}
}

type failRestoreRuntime struct{ *runtime.Local }

func (f *failRestoreRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	return nil, errors.New("forced restore failure")
}

func assertNoSnapshotBlobs(t *testing.T, dir string) {
	t.Helper()
	snaps, err := snapshot.NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	list, err := snaps.List(context.Background(), "sandboxes/")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("leaked snapshot blobs: %+v", list)
	}
}

func TestCrossNodeForkRestoreFailureCleansBlobs(t *testing.T) {
	failing := func() runtime.Runtime {
		l, err := runtime.NewLocal("")
		if err != nil {
			t.Fatal(err)
		}
		return &failRestoreRuntime{Local: l}
	}
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{
		{"node1", 1, true},
		{"node2", 2, true},
	}, nil, failing)
	c := env.api
	ctx := context.Background()

	code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var parent proto.Sandbox
	if err := json.Unmarshal(body, &parent); err != nil {
		t.Fatal(err)
	}
	if parent.NodeID != "node1" {
		t.Fatalf("parent node = %q", parent.NodeID)
	}
	code, body = c.doBody("POST", "/v1/sandboxes/"+parent.ID+"/fork", nil)
	if code < 500 {
		t.Fatalf("fork with failing restore: %d %s", code, body)
	}
	assertNoSnapshotBlobs(t, env.snapshotDir)
	list, err := env.store.ListSandboxes(ctx, "o1")
	if err != nil || len(list) != 1 || list[0].ID != parent.ID {
		t.Fatalf("records after failed fork: %+v %v", list, err)
	}
}

func TestCrossNodeForkUnreachableDestinationCleansBlobs(t *testing.T) {
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{
		{"node1", 1, true},
		{"node2", 2, true},
	})
	c := env.api
	ctx := context.Background()
	code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var parent proto.Sandbox
	if err := json.Unmarshal(body, &parent); err != nil {
		t.Fatal(err)
	}
	// Destination node becomes unreachable after registration; the gateway
	// snapshots on the source and must clean the prefix via the source node.
	env.nodeServers[1].Close()
	code, body = c.doBody("POST", "/v1/sandboxes/"+parent.ID+"/fork", nil)
	if code < 500 {
		t.Fatalf("fork with unreachable destination: %d %s", code, body)
	}
	assertNoSnapshotBlobs(t, env.snapshotDir)
	list, err := env.store.ListSandboxes(ctx, "o1")
	if err != nil || len(list) != 1 || list[0].ID != parent.ID {
		t.Fatalf("records after failed fork: %+v %v", list, err)
	}
}

func TestCrossNodeForkRequiresSharedStore(t *testing.T) {
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{
		{"node1", 1, false},
		{"node2", 2, true},
	})
	c := env.api
	var parent proto.Sandbox
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	} else if err := json.Unmarshal(body, &parent); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", c.base+"/v1/sandboxes/"+parent.ID+"/fork", nil)
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(b), "shared snapshot store") {
		t.Fatalf("fork without shared store: %d %s", resp.StatusCode, b)
	}
	var pe proto.Error
	if err := json.Unmarshal(b, &pe); err != nil || pe.Error == "" {
		t.Fatalf("error body: %q %v", b, err)
	}
}

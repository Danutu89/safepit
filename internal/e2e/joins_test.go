package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

func shortTemp(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "spjt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func plainGateway(t *testing.T, cfg app.Config) *app.App {
	t.Helper()
	cfg.Role = "gateway"
	cfg.Listen = "127.0.0.1:0"
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	a, err := app.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func postRegister(t *testing.T, base, bearer, nodeToken string, body map[string]any) (int, proto.RegisterNodeResponse, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", base+"/internal/v1/nodes/register", strings.NewReader(string(b)))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if nodeToken != "" {
		req.Header.Set(proto.HeaderNodeToken, nodeToken)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out proto.RegisterNodeResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode register response %q: %v", raw, err)
		}
	}
	return resp.StatusCode, out, raw
}

func postHeartbeat(t *testing.T, base, id, token string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/internal/v1/nodes/"+id+"/heartbeat", strings.NewReader(`{}`))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// TestJoinTokenExpiryAndNodeTokenPersistence: an expired auto join token
// rejects new nodes, but a joined node persisted its node token (0600) and a
// restarted node process re-registers with it alone even while the gateway
// still considers the node online (<30 s heartbeat).
func TestJoinTokenExpiryAndNodeTokenPersistence(t *testing.T) {
	dir := shortTemp(t)
	gw := plainGateway(t, app.Config{
		DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
		Domain: "safepit-test.local", JoinTokenTTL: time.Hour,
	})
	ctx := context.Background()
	key, err := gw.Gateway.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	nodeDir := filepath.Join(dir, "node1")
	tokenPath := filepath.Join(nodeDir, "node-token")
	startNode := func(ctx context.Context, rtDir string) *node.Node {
		rt, err := runtime.NewLocal(rtDir)
		if err != nil {
			t.Fatal(err)
		}
		snaps, err := snapshot.NewDisk(filepath.Join(rtDir, "snaps"))
		if err != nil {
			t.Fatal(err)
		}
		return node.New(node.Config{
			ID: "node-persist", Runtime: rt, Snapshots: snaps, TokenPath: tokenPath, Logger: lg,
		})
	}

	ctx1, cancel1 := context.WithCancel(ctx)
	n1 := startNode(ctx1, filepath.Join(nodeDir, "rt1"))
	if err := n1.Join(ctx1, node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}); err != nil {
		t.Fatalf("first join: %v", err)
	}
	fi, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("node-token file missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("node-token mode = %v, want 0600", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(tokenPath)
	var tf struct {
		GatewayURL string `json:"gateway_url"`
		NodeID     string `json:"node_id"`
		Token      string `json:"token"`
	}
	if err := json.Unmarshal(raw, &tf); err != nil {
		t.Fatal(err)
	}
	if tf.GatewayURL != gw.URL || tf.NodeID != "node-persist" || !strings.HasPrefix(tf.Token, "spn_") {
		t.Fatalf("node-token content = %+v", tf)
	}

	// Once the auto join token has expired, new nodes are refused.
	expireJoinTokens(t, filepath.Join(dir, "safepit.db"))
	if code, _, _ := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "node-late2", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("new node with expired join token: %d, want 401", code)
	}
	late := node.New(node.Config{ID: "node-late3", Runtime: mustLocalRuntime(t, filepath.Join(dir, "late-rt")), Logger: lg})
	if err := late.Join(ctx, node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}); err == nil {
		t.Fatal("late node joined with an expired join token")
	}
	late.Close()

	// Restart the node process immediately (gateway still has a fresh
	// heartbeat for node-persist): the persisted node token alone re-registers.
	cancel1()
	n1.Close()
	time.Sleep(30 * time.Millisecond)
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	n2 := startNode(ctx2, filepath.Join(nodeDir, "rt2"))
	defer n2.Close()
	if err := n2.Join(ctx2, node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}); err != nil {
		t.Fatalf("restart with expired join token and persisted node token: %v", err)
	}

	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}
	c := &api{t: t, base: gw.URL, key: key, hc: hc}
	var sb proto.Sandbox
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create after restart: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	if sb.NodeID != "node-persist" {
		t.Fatalf("sandbox node = %q", sb.NodeID)
	}
	res, err := c.sandbox(sb.ID).Exec(ctx, proto.ExecRequest{Shell: "echo ok"})
	if err != nil || res.Stdout != "ok\n" {
		t.Fatalf("exec after restart: %+v %v", res, err)
	}
}

func mustLocalRuntime(t *testing.T, dir string) runtime.Runtime {
	t.Helper()
	rt, err := runtime.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

// TestRegisterWithNodeTokenOnly: re-registering an already registered node
// works with only its current node token (no join token), online or stale,
// and rotates the token; a wrong token still fails.
func TestRegisterWithNodeTokenOnly(t *testing.T) {
	dir := shortTemp(t)
	gw := plainGateway(t, app.Config{DataDir: dir, Store: "sqlite", Domain: "safepit-test.local", JoinTokenTTL: time.Hour})
	ctx := context.Background()
	code, t1, raw := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "n-token", "runtime": "local"})
	if code != http.StatusOK || !strings.HasPrefix(t1.NodeToken, "spn_") {
		t.Fatalf("register: %d %s", code, raw)
	}
	// Online re-register with the node token alone (no Authorization header).
	code, t2, raw := postRegister(t, gw.URL, "", t1.NodeToken, map[string]any{"id": "n-token", "runtime": "local"})
	if code != http.StatusOK || t2.NodeToken == "" || t2.NodeToken == t1.NodeToken {
		t.Fatalf("re-register with node token alone: %d %s", code, raw)
	}
	if hb := postHeartbeat(t, gw.URL, "n-token", t1.NodeToken); hb == http.StatusNoContent {
		t.Fatal("old node token still accepted after rotation")
	}
	if hb := postHeartbeat(t, gw.URL, "n-token", t2.NodeToken); hb != http.StatusNoContent {
		t.Fatalf("new node token rejected: %d", hb)
	}
	// Wrong token without join token is refused.
	if code, _, _ := postRegister(t, gw.URL, "", "spn_wrong", map[string]any{"id": "n-token", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("wrong node token alone: %d, want 401", code)
	}
	// Stale node: node token alone still works, even with the join token
	// expired in the meantime.
	n, err := gw.Store.GetNode(ctx, "n-token")
	if err != nil {
		t.Fatal(err)
	}
	n.LastHeartbeat = time.Now().UTC().Add(-2 * time.Hour)
	if err := gw.Store.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	expireJoinTokens(t, filepath.Join(dir, "safepit.db"))
	code, t3, raw := postRegister(t, gw.URL, "", t2.NodeToken, map[string]any{"id": "n-token", "runtime": "local"})
	if code != http.StatusOK || t3.NodeToken == "" || t3.NodeToken == t2.NodeToken {
		t.Fatalf("stale re-register with node token alone after join token expiry: %d %s", code, raw)
	}
	// And a different node cannot use the expired join token.
	if code, _, _ := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "n-other", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("expired join token for new node: %d, want 401", code)
	}
}

// TestJoinTokenMaxUsesAndRevoke: operator-created tokens honour max_uses and
// revocation through the store.
func TestJoinTokenMaxUsesAndRevoke(t *testing.T) {
	gw := plainGateway(t, app.Config{DataDir: shortTemp(t), Store: "memory", Domain: "safepit-test.local"})
	ctx := context.Background()
	js := gw.Store.(store.JoinTokenStore)
	now := time.Now().UTC()
	if err := js.CreateJoinToken(ctx, store.JoinToken{
		ID: "jt_custom", TokenHash: store.HashKey("spj_custom"), CreatedAt: now, MaxUses: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := postRegister(t, gw.URL, "spj_custom", "", map[string]any{"id": "m1", "runtime": "local"}); code != http.StatusOK {
		t.Fatalf("use 1: %d %s", code, raw)
	}
	if code, _, raw := postRegister(t, gw.URL, "spj_custom", "", map[string]any{"id": "m2", "runtime": "local"}); code != http.StatusOK {
		t.Fatalf("use 2: %d %s", code, raw)
	}
	if code, _, _ := postRegister(t, gw.URL, "spj_custom", "", map[string]any{"id": "m3", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("use over max: %d, want 401", code)
	}
	row, err := js.GetJoinToken(ctx, "jt_custom")
	if err != nil || row.Uses != 2 {
		t.Fatalf("uses = %d, err=%v, want 2", row.Uses, err)
	}
	if err := js.RevokeJoinToken(ctx, "jt_custom", now); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := postRegister(t, gw.URL, "spj_custom", "", map[string]any{"id": "m4", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("revoked token accepted: %d", code)
	}
	// Explicit join token keeps working without expiry regardless of TTL.
	exp := now.Add(-time.Second)
	_ = js.CreateJoinToken(ctx, store.JoinToken{ID: "jt_expired", TokenHash: store.HashKey("spj_expired"), CreatedAt: now, ExpiresAt: &exp})
	if code, _, _ := postRegister(t, gw.URL, "spj_expired", "", map[string]any{"id": "m5", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("expired token accepted: %d", code)
	}
}

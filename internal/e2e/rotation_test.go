package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

func readNodeTokenFile(t *testing.T, path string) (token, previous string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	var f struct {
		Token    string `json:"token"`
		Previous string `json:"previous"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("decode token file: %v", err)
	}
	return f.Token, f.Previous
}

// ageNodeToken makes the node's current token older than any TTL used here, so
// exactly one rotation is due and the token it yields stays fresh. Only for a
// node whose heartbeats the test itself sends.
func ageNodeToken(t *testing.T, st store.Store, id string) {
	t.Helper()
	n, err := st.GetNode(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n.TokenIssuedAt = time.Now().UTC().Add(-2 * time.Hour)
	if err := st.UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

// TestNodeTokenRotationTunnelAndDirect: with --node-token-ttl a node's token
// rotates at a heartbeat in both tunnel and direct mode; the new token works
// for gateway->node calls and the old one is rejected by the gateway.
func TestNodeTokenRotationTunnelAndDirect(t *testing.T) {
	for _, mode := range []string{"tunnel", "direct"} {
		t.Run(mode, func(t *testing.T) {
			dir := shortTemp(t)
			gw := plainGateway(t, app.Config{
				DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
				Domain: "safepit-test.local", NodeTokenTTL: time.Hour, HeartbeatInterval: 25 * time.Millisecond,
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			key, err := gw.Gateway.CreateAPIKey(ctx, "o1", "test")
			if err != nil {
				t.Fatal(err)
			}
			lg := slog.New(slog.NewTextHandler(io.Discard, nil))
			nodeDir := filepath.Join(dir, mode)
			tokenPath := filepath.Join(nodeDir, "node-token")
			rt, err := runtime.NewLocal(filepath.Join(nodeDir, "rt"))
			if err != nil {
				t.Fatal(err)
			}
			snaps, err := snapshot.NewDisk(filepath.Join(nodeDir, "snaps"))
			if err != nil {
				t.Fatal(err)
			}
			id := "node-rot-" + mode
			n := node.New(node.Config{ID: id, Runtime: rt, Snapshots: snaps, TokenPath: tokenPath, Logger: lg})
			defer n.Close()
			jc := node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}
			if mode == "direct" {
				ts := httptest.NewServer(n.Handler())
				defer ts.Close()
				jc.AdvertiseURL = ts.URL
			}
			if err := n.Join(ctx, jc); err != nil {
				t.Fatal(err)
			}
			t1, _ := readNodeTokenFile(t, tokenPath)
			if t1 == "" {
				t.Fatal("initial node token not persisted")
			}
			// Make t1 (and only t1) due for rotation. The node's own heartbeat may
			// write the row back with the old time, so it is repeated in the loop.
			db, err := sql.Open("sqlite", store.NewSQLiteDSN(filepath.Join(dir, "safepit.db")))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ageT1 := func() {
				if _, err := db.Exec("UPDATE nodes SET token_issued_at = ? WHERE id = ? AND token_hash = ? AND pending_token_hash = ''",
					time.Now().Add(-2*time.Hour).UnixNano(), id, store.HashKey(t1)); err != nil {
					t.Fatal(err)
				}
			}
			var row store.Node
			deadline := time.Now().Add(5 * time.Second)
			for {
				ageT1()
				row, err = gw.Store.GetNode(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				cur, _ := readNodeTokenFile(t, tokenPath)
				if cur != "" && cur != t1 && row.PendingTokenHash == "" && row.TokenHash == store.HashKey(cur) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("token did not rotate: old=%q cur=%q row=%+v", t1, cur, row)
				}
				time.Sleep(5 * time.Millisecond)
			}
			t2, prev := readNodeTokenFile(t, tokenPath)
			if t2 == t1 || row.TokenHash != store.HashKey(t2) {
				t.Fatalf("rotated token mismatch: t1=%q t2=%q row=%+v", t1, t2, row)
			}
			if prev != t1 {
				t.Fatalf("previous token = %q, want old %q", prev, t1)
			}
			if hb := postHeartbeat(t, gw.URL, id, t1); hb != http.StatusNotFound {
				t.Fatalf("old node token after promotion: %d, want 404", hb)
			}
			if hb := postHeartbeat(t, gw.URL, id, t2); hb != http.StatusNoContent {
				t.Fatalf("new node token rejected: %d", hb)
			}
			hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}
			c := &api{t: t, base: gw.URL, key: key, hc: hc}
			var sb proto.Sandbox
			if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
				t.Fatalf("create after rotation: %d %s", code, body)
			} else if err := json.Unmarshal(body, &sb); err != nil {
				t.Fatal(err)
			}
			res, err := c.sandbox(sb.ID).Exec(ctx, proto.ExecRequest{Shell: "echo ok"})
			if err != nil || res.Stdout != "ok\n" {
				t.Fatalf("exec after rotation: %+v %v", res, err)
			}
		})
	}
}

// TestNodeTokenRotationLostResponse: if the heartbeat response carrying the
// new token is lost, the next heartbeat with the old token gets the same
// pending token; the old token stays valid until the new one is first used.
func TestNodeTokenRotationLostResponse(t *testing.T) {
	gw := plainGateway(t, app.Config{
		DataDir: shortTemp(t), Store: "memory", Domain: "safepit-test.local",
		NodeTokenTTL: time.Hour,
	})
	ctx := context.Background()
	code, reg, raw := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "n-lost", "runtime": "local"})
	if code != http.StatusOK {
		t.Fatalf("register: %d %s", code, raw)
	}
	t1 := reg.NodeToken
	ageNodeToken(t, gw.Store, "n-lost")
	hb := func(token string) (int, proto.HeartbeatResponse) {
		t.Helper()
		req, _ := http.NewRequest("POST", gw.URL+"/internal/v1/nodes/n-lost/heartbeat", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out proto.HeartbeatResponse
		b, _ := io.ReadAll(resp.Body)
		if len(b) > 0 {
			if err := json.Unmarshal(b, &out); err != nil {
				t.Fatalf("heartbeat response %q: %v", b, err)
			}
		}
		return resp.StatusCode, out
	}
	// First heartbeat: gateway stores pending and returns it; we pretend the
	// response was lost.
	st, r1 := hb(t1)
	if st != http.StatusOK || r1.NodeToken == "" {
		t.Fatalf("first heartbeat: %d %+v", st, r1)
	}
	row, err := gw.Store.GetNode(ctx, "n-lost")
	if err != nil {
		t.Fatal(err)
	}
	if row.TokenHash != store.HashKey(t1) || row.PendingTokenHash != store.HashKey(r1.NodeToken) {
		t.Fatalf("row after lost response: %+v", row)
	}
	// Old token is still valid; the same pending token is resent.
	st, r2 := hb(t1)
	if st != http.StatusOK || r2.NodeToken != r1.NodeToken {
		t.Fatalf("second heartbeat old token: %d %+v (want pending %q)", st, r2, r1.NodeToken)
	}
	// First use of the pending token promotes it to current.
	if st, _ := hb(r1.NodeToken); st != http.StatusNoContent {
		t.Fatalf("heartbeat with pending token: %d, want 204", st)
	}
	row, err = gw.Store.GetNode(ctx, "n-lost")
	if err != nil {
		t.Fatal(err)
	}
	if row.TokenHash != store.HashKey(r1.NodeToken) || row.PendingTokenHash != "" {
		t.Fatalf("row after promotion: %+v", row)
	}
	if st, _ := hb(t1); st != http.StatusNotFound {
		t.Fatalf("old token after promotion: %d, want 404", st)
	}
	if st, _ := hb(r1.NodeToken); st != http.StatusNoContent {
		t.Fatalf("promoted token rejected: %d", st)
	}
}

// TestNodeTokenCrashBetweenPersistAndUse: the node persisted the pending
// token then crashed before using it; after restart the persisted pending
// token promotes it, even with an expired join token.
// expireJoinTokens makes every join token in the SQLite store expired.
func expireJoinTokens(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE join_tokens SET expires_at = ?", time.Now().Add(-time.Minute).UnixNano()); err != nil {
		t.Fatal(err)
	}
}

func TestNodeTokenCrashBetweenPersistAndUse(t *testing.T) {
	dir := shortTemp(t)
	gw := plainGateway(t, app.Config{
		DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"), Domain: "safepit-test.local",
		NodeTokenTTL: time.Hour, JoinTokenTTL: time.Hour,
	})
	ctx := context.Background()
	code, reg, raw := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "n-crash", "runtime": "local"})
	if code != http.StatusOK {
		t.Fatalf("register: %d %s", code, raw)
	}
	t1 := reg.NodeToken
	ageNodeToken(t, gw.Store, "n-crash")
	req, _ := http.NewRequest("POST", gw.URL+"/internal/v1/nodes/n-crash/heartbeat", nil)
	req.Header.Set("Authorization", "Bearer "+t1)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var hb proto.HeartbeatResponse
	json.NewDecoder(resp.Body).Decode(&hb)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hb.NodeToken == "" {
		t.Fatalf("heartbeat issuing pending: %d %+v", resp.StatusCode, hb)
	}
	t2 := hb.NodeToken
	// Simulate the node having persisted t2 and crashing before switching.
	tokenPath := filepath.Join(dir, "node-token")
	f, _ := os.Create(tokenPath)
	json.NewEncoder(f).Encode(map[string]string{
		"gateway_url": gw.URL, "node_id": "n-crash", "token": t2, "previous": t1,
	})
	f.Close()
	os.Chmod(tokenPath, 0o600)

	// Restart the node process: it loads t2, which is still pending on the
	// gateway. The join token expired in the meantime.
	expireJoinTokens(t, filepath.Join(dir, "safepit.db"))
	if code, _, raw := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "n-other", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("expired join token: %d %s, want 401", code, raw)
	}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	rt, err := runtime.NewLocal(filepath.Join(dir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{ID: "n-crash", Runtime: rt, TokenPath: tokenPath, Logger: lg})
	defer n.Close()
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	if err := n.Join(ctx2, node.JoinConfig{GatewayURL: gw.URL, JoinToken: gw.JoinToken}); err != nil {
		t.Fatalf("restart with persisted pending token and expired join token: %v", err)
	}
	// The pending token alone was enough to authenticate the re-register;
	// the gateway issued a fresh token.
	t3, _ := readNodeTokenFile(t, tokenPath)
	if t3 == "" || t3 == t2 || t3 == t1 {
		t.Fatalf("token after restart = %q (t1=%q t2=%q)", t3, t1, t2)
	}
	if hb := postHeartbeat(t, gw.URL, "n-crash", t3); hb != http.StatusNoContent {
		t.Fatalf("new token after restart rejected: %d", hb)
	}
	if hb := postHeartbeat(t, gw.URL, "n-crash", t1); hb != http.StatusNotFound {
		t.Fatalf("old token after restart: %d, want 404", hb)
	}
}

// TestHAAnyReplicaHandlesRotationSteps: pending token is stored encrypted;
// replica A issues it, replica B resends the same pending token after a lost
// response and promotes it when used.
func TestHAAnyReplicaHandlesRotationSteps(t *testing.T) {
	dir := shortTemp(t)
	start := func() *app.App {
		a, err := app.Start(context.Background(), app.Config{
			Role: "gateway", Listen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
			Domain: "safepit-test.local", HA: true, NodeTokenTTL: time.Hour,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
	a := start()
	b := start()
	ctx := context.Background()
	code, reg, raw := postRegister(t, a.URL, a.JoinToken, "", map[string]any{"id": "ha-node", "runtime": "local"})
	if code != http.StatusOK {
		t.Fatalf("register on A: %d %s", code, raw)
	}
	t1 := reg.NodeToken
	ageNodeToken(t, a.Store, "ha-node")
	req, _ := http.NewRequest("POST", a.URL+"/internal/v1/nodes/ha-node/heartbeat", nil)
	req.Header.Set("Authorization", "Bearer "+t1)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var hb proto.HeartbeatResponse
	json.NewDecoder(resp.Body).Decode(&hb)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hb.NodeToken == "" {
		t.Fatalf("A issuing pending: %d %+v", resp.StatusCode, hb)
	}
	t2 := hb.NodeToken
	row, err := a.Store.GetNode(ctx, "ha-node")
	if err != nil {
		t.Fatal(err)
	}
	if row.PendingTokenHash != store.HashKey(t2) || row.PendingTokenEnc == "" || row.PendingTokenEnc == t2 {
		t.Fatalf("pending token not stored encrypted: %+v", row)
	}
	// B must decrypt and resend the same pending token to an old-token heartbeat.
	send := func(base, token string) (int, string) {
		t.Helper()
		rq, _ := http.NewRequest("POST", base+"/internal/v1/nodes/ha-node/heartbeat", nil)
		rq.Header.Set("Authorization", "Bearer "+token)
		rs, err := http.DefaultClient.Do(rq)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Body.Close()
		var out proto.HeartbeatResponse
		body, _ := io.ReadAll(rs.Body)
		if len(body) > 0 {
			json.Unmarshal(body, &out)
		}
		return rs.StatusCode, out.NodeToken
	}
	if st, tok := send(b.URL, t1); st != http.StatusOK || tok != t2 {
		t.Fatalf("B resending pending after lost response: %d %q (want %q)", st, tok, t2)
	}
	// B promotes the pending token when it is first used.
	if st, _ := send(b.URL, t2); st != http.StatusNoContent {
		t.Fatalf("B promoting pending token: %d", st)
	}
	row, err = b.Store.GetNode(ctx, "ha-node")
	if err != nil {
		t.Fatal(err)
	}
	if row.TokenHash != store.HashKey(t2) || row.PendingTokenHash != "" {
		t.Fatalf("row after promotion on B: %+v", row)
	}
	if st, _ := send(a.URL, t1); st != http.StatusNotFound {
		t.Fatalf("old token on A after promotion on B: %d, want 404", st)
	}
	if st, _ := send(a.URL, t2); st != http.StatusNoContent {
		t.Fatalf("A rejected promoted token: %d", st)
	}
}

// TestNodeTokenRevoke: revoking a node's token rejects it, drops its tunnels
// on every replica within a heartbeat, and the node can come back only with a
// valid join token.
func TestNodeTokenRevoke(t *testing.T) {
	dir := shortTemp(t)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := func() *app.App {
		a, err := app.Start(context.Background(), app.Config{
			Role: "gateway", Listen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
			Domain: "safepit-test.local", HA: true, HeartbeatInterval: 50 * time.Millisecond,
			JoinTokenTTL: time.Hour, Logger: lg,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
	a := start()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	front := newTCPFront(t, a.URL)
	nodeDir := filepath.Join(dir, "node")
	rt, err := runtime.NewLocal(filepath.Join(nodeDir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(nodeDir, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{ID: "node-rev", Runtime: rt, Snapshots: snaps, TokenPath: filepath.Join(nodeDir, "node-token"), Logger: lg})
	defer n.Close()
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: front.URL(), JoinToken: a.JoinToken}); err != nil {
		t.Fatal(err)
	}
	b := start()
	waitFor(t, 5*time.Second, "node tunnels parked on replica A", func() bool {
		routes, err := a.Store.(store.NodeRouteStore).ListNodeRoutes(ctx, "node-rev", "", time.Now().UTC().Add(-10*time.Second), time.Now().UTC().Add(-10*time.Second))
		return err == nil && len(routes) >= 1 && routes[0].ID == a.Gateway.ReplicaID()
	})
	// The join token expires, so the node cannot come back with it.
	expireJoinTokens(t, filepath.Join(dir, "safepit.db"))
	row, err := a.Store.GetNode(ctx, "node-rev")
	if err != nil {
		t.Fatal(err)
	}
	oldToken := ""
	if tok, _ := readNodeTokenFile(t, filepath.Join(nodeDir, "node-token")); tok != "" {
		oldToken = tok
	}
	if oldToken == "" || row.TokenHash != store.HashKey(oldToken) {
		t.Fatal("could not read current node token")
	}

	// Create a sandbox before revoking so we can observe that both replicas
	// stop reaching the node.
	key, err := a.Gateway.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	c := &api{t: t, base: a.URL, key: key, hc: hc}
	var sb proto.Sandbox
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create before revoke: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	if res, err := c.sandbox(sb.ID).Exec(ctx, proto.ExecRequest{Shell: "echo before"}); err != nil || res.Stdout != "before\n" {
		t.Fatalf("exec before revoke: %+v %v", res, err)
	}

	// Revoke on the shared store (what `sp node revoke` does).
	if err := a.Store.(store.NodeTokenStore).RevokeNodeToken(ctx, "node-rev", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	execStatus := func(base string) int {
		req, _ := http.NewRequest("POST", base+"/v1/sandboxes/"+sb.ID+"/exec", strings.NewReader(`{"shell":"echo after"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	// Within a heartbeat (sync poll is <= heartbeat/2) every replica drops the
	// node's tunnels and cached connections; routes vanish and both replicas
	// answer 503 for the sandbox.
	waitFor(t, 5*time.Second, "tunnels dropped on all replicas", func() bool {
		routes, err := a.Store.(store.NodeRouteStore).ListNodeRoutes(ctx, "node-rev", "", time.Now().UTC().Add(-10*time.Second), time.Now().UTC().Add(-10*time.Second))
		if err != nil || len(routes) != 0 {
			return false
		}
		return execStatus(a.URL) == http.StatusServiceUnavailable && execStatus(b.URL) == http.StatusServiceUnavailable
	})
	if code, _, _ := postRegister(t, a.URL, "", oldToken, map[string]any{"id": "node-rev", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("register with revoked node token alone: %d, want 401", code)
	}
	if code, _, _ := postRegister(t, a.URL, a.JoinToken, oldToken, map[string]any{"id": "node-rev", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("register with revoked node token and expired join token: %d, want 401", code)
	}
	if code, _, _ := postRegister(t, a.URL, "", "", map[string]any{"id": "node-rev", "runtime": "local"}); code != http.StatusUnauthorized {
		t.Fatalf("register after revoke without join token: %d, want 401", code)
	}
	if hb := postHeartbeat(t, a.URL, "node-rev", oldToken); hb != http.StatusNotFound {
		t.Fatalf("revoked node token on heartbeat: %d, want 404", hb)
	}
	// The running node's re-register attempts fail: the row stays revoked.
	time.Sleep(250 * time.Millisecond)
	row, err = a.Store.GetNode(ctx, "node-rev")
	if err != nil {
		t.Fatal(err)
	}
	if row.State != "revoked" || row.TokenHash != "" {
		t.Fatalf("revoked node came back with expired join token: %+v", row)
	}

	// A valid join token lets the node come back.
	js := a.Store.(store.JoinTokenStore)
	const fresh = "spj_fresh_revoke_token"
	if err := js.CreateJoinToken(ctx, store.JoinToken{
		ID: "jt_fresh", TokenHash: store.HashKey(fresh), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	code, reg, raw := postRegister(t, a.URL, fresh, "", map[string]any{"id": "node-rev", "runtime": "local"})
	if code != http.StatusOK || reg.NodeToken == "" {
		t.Fatalf("come back with valid join token: %d %s", code, raw)
	}
	if hb := postHeartbeat(t, a.URL, "node-rev", reg.NodeToken); hb != http.StatusNoContent {
		t.Fatalf("new token after re-register rejected: %d", hb)
	}
}

// TestNodeTokenForceRotation: `sp node rotate` forces rotation at the next
// heartbeat even when automatic rotation (--node-token-ttl=0) is off.
func TestNodeTokenForceRotation(t *testing.T) {
	gw := plainGateway(t, app.Config{DataDir: shortTemp(t), Store: "memory", Domain: "safepit-test.local"})
	ctx := context.Background()
	code, reg, raw := postRegister(t, gw.URL, gw.JoinToken, "", map[string]any{"id": "n-force", "runtime": "local"})
	if code != http.StatusOK {
		t.Fatalf("register: %d %s", code, raw)
	}
	t1 := reg.NodeToken
	if hb := postHeartbeat(t, gw.URL, "n-force", t1); hb != http.StatusNoContent {
		t.Fatalf("plain heartbeat: %d", hb)
	}
	if err := gw.Store.(store.NodeTokenStore).RequestNodeTokenRotation(ctx, "n-force"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", gw.URL+"/internal/v1/nodes/n-force/heartbeat", nil)
	req.Header.Set("Authorization", "Bearer "+t1)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("forced rotation heartbeat: %d", resp.StatusCode)
	}
	var hb proto.HeartbeatResponse
	if err := json.NewDecoder(resp.Body).Decode(&hb); err != nil {
		t.Fatal(err)
	}
	if hb.NodeToken == "" || hb.NodeToken == t1 {
		t.Fatalf("forced rotation returned %q", hb.NodeToken)
	}
	row, err := gw.Store.GetNode(ctx, "n-force")
	if err != nil {
		t.Fatal(err)
	}
	if row.TokenRotate {
		t.Fatal("force-rotate flag not cleared after issuing pending token")
	}
	if hb := postHeartbeat(t, gw.URL, "n-force", hb.NodeToken); hb != http.StatusNoContent {
		t.Fatalf("promote forced token: %d", hb)
	}
}

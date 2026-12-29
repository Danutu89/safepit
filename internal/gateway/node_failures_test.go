package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func joinServer(t *testing.T) (*testServer, *badStore) {
	t.Helper()
	st := newBadStore()
	s := newTestServer(t, st, func(c *Config) { c.JoinToken = "join" })
	s.baseCancel() // stop the periodic loop: the tests drive syncNodes themselves
	return s, st
}

func (s *testServer) heartbeat(tok string) (int, string) {
	s.t.Helper()
	rec := s.nodeCall("POST", "n1/heartbeat", tok, `{"sandboxes":0}`, "")
	var out proto.HeartbeatResponse
	if rec.Code == http.StatusOK {
		out = decode[proto.HeartbeatResponse](s.t, rec.Body.String())
	}
	return rec.Code, out.NodeToken
}

// A registration that isn't stored changes nothing: the node goes on with the
// token it has, and tries again.
func TestRegisterThatIsNotStored(t *testing.T) {
	s, st := joinServer(t)
	const body = `{"id":"n1","runtime":"local"}`
	for _, method := range []string{"GetNode", "UpsertNode"} {
		st.breaks(method, 1)
		if rec := s.nodeCall("POST", "register", "join", body, ""); rec.Code != 500 || containsAny(rec.Body.String(), "chaos", "10.9.8.7") {
			t.Errorf("first registration without %s: %d %s", method, rec.Code, rec.Body)
		}
		st.mend()
		if _, ok := s.nodes.get("n1"); ok {
			t.Fatalf("without %s the node is connected all the same", method)
		}
	}
	tok := s.register("n1", "")
	st.breaks("UpsertNodeIfNotRevoked", 1)
	if rec := s.nodeCall("POST", "register", "", body, tok); rec.Code != 500 || containsAny(rec.Body.String(), "chaos", "10.9.8.7") {
		t.Errorf("registration again: %d %s", rec.Code, rec.Body)
	}
	st.mend()
	if code, _ := s.heartbeat(tok); code != 204 {
		t.Errorf("the token from before the failure: %d", code)
	}

	// Revoked while it registers: the revocation wins.
	st.on("UpsertNodeIfNotRevoked", func(int) error { return st.Memory.RevokeNodeToken(t.Context(), "n1", time.Now()) })
	if rec := s.nodeCall("POST", "register", "", body, tok); rec.Code != 503 {
		t.Errorf("registration of a node being revoked: %d %s", rec.Code, rec.Body)
	}
	if n, err := st.Memory.GetNode(t.Context(), "n1"); err != nil || n.State != "revoked" {
		t.Errorf("the node is %q %v, want revoked", n.State, err)
	}
}

// What a node can't be called, or what the store can't hold, isn't registered.
func TestRegisterRefusals(t *testing.T) {
	s, st := joinServer(t)
	for body, want := range map[string]int{
		`{`:                                 400,
		`{"runtime":"local"}`:               400,
		`{"id":"n1","url":"ftp://x"}`:       400,
		`{"id":"a/b"}`:                      400,
		`{"id":"n1","runtime":"\u0000"}`:    400,
		`{"id":"n1","capacity":3000000000}`: 400,
	} {
		if rec := s.nodeCall("POST", "register", "join", body, ""); rec.Code != want {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if rec := s.nodeCall("POST", "register", "wrong", `{"id":"n1"}`, ""); rec.Code != 401 {
		t.Errorf("a wrong join token: %d", rec.Code)
	}
	if l, err := st.Memory.ListNodes(t.Context()); err != nil || len(l) != 0 {
		t.Errorf("registered: %+v %v", l, err)
	}
}

// changing makes every write of a node's row lose against another one, up to
// the given number of times.
func changing(t *testing.T, st *badStore, times int) {
	st.on("UpsertNodeIfNotRevoked", func(n int) error {
		if n > times {
			return nil
		}
		row, err := st.Memory.GetNode(t.Context(), "n1")
		if err != nil {
			return err
		}
		row.PendingTokenHash = store.HashKey(fmt.Sprint("somebody else's ", n))
		return st.Memory.UpsertNode(t.Context(), row)
	})
}

// A heartbeat that loses against another change of the row reads it again, a
// few times, and never takes a change back.
func TestHeartbeatOfAChangingRow(t *testing.T) {
	s, st := joinServer(t)
	tok := s.register("n1", "")
	changing(t, st, 1)
	code, next := s.heartbeat(tok)
	if code != 200 || next == "" {
		t.Fatalf("after one lost write: %d", code)
	}
	if code, _ := s.heartbeat(next); code != 204 {
		t.Errorf("the token it was given: %d", code)
	}
	tok = next
	changing(t, st, nodeWriteTries)
	if code, _ := s.heartbeat(tok); code != 503 {
		t.Errorf("a row that always changes: %d", code)
	}
	st.breaks("UpsertNodeIfNotRevoked", 1)
	if rec := s.nodeCall("POST", "n1/heartbeat", tok, "{}", ""); rec.Code != 500 || containsAny(rec.Body.String(), "chaos", "10.9.8.7") {
		t.Errorf("without the store: %d %s", rec.Code, rec.Body)
	}
	st.mend()
	if code, _ := s.heartbeat(tok); code >= 300 {
		t.Errorf("once the store is back: %d", code)
	}
}

// The gateway restarted and no longer knows the token it gave: the node gets
// another one, and the one nobody confirmed is void.
func TestPendingTokenForgotten(t *testing.T) {
	s, st := joinServer(t)
	old := s.register("n1", "")
	if err := st.RequestNodeTokenRotation(t.Context(), "n1"); err != nil {
		t.Fatal(err)
	}
	_, lost := s.heartbeat(old)
	if _, again := s.heartbeat(old); lost == "" || again != lost {
		t.Fatal("a repeated heartbeat got another token")
	}
	s.forgetPendingPlain("n1")
	_, tok := s.heartbeat(old)
	if tok == "" || tok == lost {
		t.Fatal("no new token instead of the forgotten one")
	}
	if code, _ := s.heartbeat(lost); code != 404 {
		t.Errorf("the forgotten token: %d", code)
	}
	if code, _ := s.heartbeat(tok); code != 204 {
		t.Errorf("the new token: %d", code)
	}
	if code, _ := s.heartbeat(old); code != 404 {
		t.Errorf("the token from before: %d", code)
	}
}

// A tunnel opened with a token that rotates needs the rotation stored.
func TestTunnelWithAPendingToken(t *testing.T) {
	s, st := joinServer(t)
	url := serveNode(t, s.Handler())
	old := s.register("n1", "")
	rotate := func(from string) string {
		t.Helper()
		if err := st.RequestNodeTokenRotation(t.Context(), "n1"); err != nil {
			t.Fatal(err)
		}
		_, tok := s.heartbeat(from)
		if tok == "" {
			t.Fatal("no new token")
		}
		return tok
	}
	tok := rotate(old)
	st.breaks("UpsertNodeIfNotRevoked", 1)
	if _, _, code := openTunnel(t, url, "n1", tok, ""); code != 500 {
		t.Errorf("without the store: %d", code)
	}
	st.mend()
	nc, _ := s.nodes.get("n1")
	if len(nc.pool) != 0 || nc.getToken() != old {
		t.Error("the token changed without being stored")
	}
	if _, _, code := openTunnel(t, url, "n1", tok, ""); code != 101 {
		t.Errorf("once the store is back: %d", code)
	}
	if nc.getToken() != tok {
		t.Error("the gateway calls the node with its old token")
	}
	if _, _, code := openTunnel(t, url, "n1", old, ""); code != 401 {
		t.Errorf("a tunnel with the old token: %d", code)
	}

	// Somebody else takes the pending token away while the tunnel opens.
	tok = rotate(tok)
	changing(t, st, 1)
	if _, _, code := openTunnel(t, url, "n1", tok, ""); code != 401 {
		t.Errorf("a token that was replaced meanwhile: %d", code)
	}
}

func TestTunnelRefusals(t *testing.T) {
	s, _ := joinServer(t)
	url := serveNode(t, s.Handler())
	tok := s.register("n1", "http://127.0.0.1:1")
	if _, _, code := openTunnel(t, url, "n1", tok, ""); code != 409 {
		t.Errorf("a node that is called directly: %d", code)
	}
	if _, _, code := openTunnel(t, url, "n2", tok, ""); code != 401 {
		t.Errorf("an unknown node: %d", code)
	}
}

// On a replica that never saw the node the same answers hold.
func TestTunnelOfADirectNodeOnAnotherReplica(t *testing.T) {
	st := store.NewMemory()
	one, two := newReplica(t, st, "r1", nil), newReplica(t, st, "r2", nil)
	tok := one.register("n1", "http://127.0.0.1:1")
	if _, _, code := openTunnel(t, serveNode(t, two.Handler()), "n1", tok, ""); code != 409 {
		t.Errorf("got %d", code)
	}
}

// The bytes a node sends right behind its request belong to the tunnel.
func TestTunnelKeepsEarlyBytes(t *testing.T) {
	s, _ := joinServer(t)
	tok := s.register("n1", "")
	if _, _, code := openTunnel(t, serveNode(t, s.Handler()), "n1", tok, "early"); code != 101 {
		t.Fatal(code)
	}
	nc, _ := s.nodes.get("n1")
	c, err := nc.take(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b := make([]byte, 5)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Read(b); err != nil || string(b) != "early" {
		t.Errorf("%q %v", b, err)
	}
}

// A call takes the first tunnel that still works, and says that nothing was sent
// when there is none.
func TestTakeATunnel(t *testing.T) {
	nc := newNodeConn("n1", "tok", "")
	dead, deadEnd := net.Pipe()
	deadEnd.Close()
	good, node := net.Pipe()
	for _, c := range []net.Conn{dead, good} {
		if !nc.park(c) {
			t.Fatal("not parked")
		}
	}
	sign := make(chan byte, 1)
	go func() { b := []byte{0}; _, _ = node.Read(b); sign <- b[0] }()
	c, err := nc.take(t.Context())
	if err != nil || c != good {
		t.Fatalf("took %v %v", c, err)
	}
	if b := <-sign; b != 1 {
		t.Errorf("the node was told %d", b)
	}

	gone, leave := context.WithCancel(t.Context())
	leave()
	if _, err := nc.take(gone); !errors.Is(err, errNoTunnel) || !nodeDidNothing(err) {
		t.Errorf("no tunnel: %v", err)
	}
	nc.close()
	if _, err := nc.take(t.Context()); !errors.Is(err, errNoTunnel) {
		t.Errorf("a closed one: %v", err)
	}
	if nc.park(good) {
		t.Error("a closed one takes tunnels")
	}
}

// The sync doesn't take a store that fails for one without nodes.
func TestNodeSyncWithoutTheStore(t *testing.T) {
	s, st := joinServer(t)
	s.register("n1", "")
	for _, method := range []string{"ListNodes", "GetNode"} {
		st.breaks(method, 1)
		s.syncNodes()
		if _, ok := s.nodes.get("n1"); !ok {
			t.Fatalf("without %s the node was dropped", method)
		}
		st.mend()
	}
	// The row says something else, but it can't be read again to be sure.
	row, err := st.Memory.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	row.TokenHash = store.HashKey("another")
	if err := st.Memory.UpsertNode(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	st.breaks("GetNode", 1)
	s.syncNodes()
	if _, ok := s.nodes.get("n1"); !ok {
		t.Fatal("dropped on a guess")
	}
	st.mend()
	s.syncNodes()
	if _, ok := s.nodes.get("n1"); ok {
		t.Fatal("a node whose token was replaced is still connected")
	}
}

package gateway

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// newReplica is a gateway on st that other replicas reach through a socket.
func newReplica(t *testing.T, st store.Store, id string, mod func(*Config)) *testServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "sp") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	return newTestServer(t, st, func(c *Config) {
		c.HA, c.ReplicaID, c.ClusterSecret = true, id, "cluster-secret-of-the-tests"
		c.RelaySocket, c.RelayListener = sock, ln
		c.PreviewSecret, c.PolicyKey, c.JoinToken = "preview-secret-of-the-tests", "policy-key-of-the-tests", "join"
		if mod != nil {
			mod(c)
		}
	})
}

// eventually waits until ok, which must come by itself.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("it never came to this: %s", what)
		}
	}
}

func (s *testServer) register(id, url string) string {
	s.t.Helper()
	rec := s.nodeCall("POST", "register", "join", `{"id":"`+id+`","runtime":"local","url":"`+url+`","capacity":10}`, "")
	if rec.Code != 200 {
		s.t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	return decode[proto.RegisterNodeResponse](s.t, rec.Body.String()).NodeToken
}

// nodeCall is a call of a node to the gateway: path is below /internal/v1/nodes/.
func (s *testServer) nodeCall(method, path, tok, body, nodeToken string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(method, "http://api.test.local/internal/v1/nodes/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set(proto.HeaderNodeToken, nodeToken)
	if strings.HasSuffix(path, "/tunnel") {
		req.Header.Set("Upgrade", tunnelUpgrade)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// openTunnel dials the gateway at url as node id does, and returns the
// connection once it was taken over. extra is sent with the request.
func openTunnel(t *testing.T, url, id, tok, extra string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_, _ = io.WriteString(c, "GET /internal/v1/nodes/"+id+"/tunnel HTTP/1.1\r\nHost: api.test.local\r\nAuthorization: Bearer "+tok+
		"\r\nConnection: Upgrade\r\nUpgrade: "+tunnelUpgrade+"\r\n\r\n"+extra)
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, r, resp.StatusCode
}

// oneConn is a listener for one connection.
type oneConn struct {
	c    chan net.Conn
	addr net.Addr
}

func (l *oneConn) Accept() (net.Conn, error) {
	c, ok := <-l.c
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return l.addr }

// readerConn is a connection whose first bytes were read already.
type readerConn struct {
	net.Conn
	r io.Reader
}

func (c readerConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// tunnelNode serves h over n tunnels to the gateway at url.
func tunnelNode(t *testing.T, url, id, tok string, n int, h http.Handler) {
	t.Helper()
	for range n {
		c, r, code := openTunnel(t, url, id, tok, "")
		if code != http.StatusSwitchingProtocols {
			t.Fatalf("tunnel: %d", code)
		}
		go func() {
			if b, err := r.ReadByte(); err != nil || b != 1 { // the sign that it is taken
				return
			}
			l := &oneConn{c: make(chan net.Conn, 1), addr: c.LocalAddr()}
			l.c <- readerConn{c, r}
			close(l.c)
			_ = http.Serve(l, h)
		}()
	}
}

// A node with tunnels to one replica is reached from the other one too, and the
// secret that lets the replicas talk doesn't get to the node.
func TestRelayToTheReplicaWithTheTunnels(t *testing.T) {
	st := store.NewMemory()
	one, two := newReplica(t, st, "r1", nil), newReplica(t, st, "r2", nil)
	tok := one.register("n1", "")
	var leaked, wrongToken bool
	tunnelNode(t, serveNode(t, one.Handler()), "n1", tok, 3, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = leaked || r.Header.Get(headerClusterSecret) != "" || r.Header.Get("Authorization") != ""
		wrongToken = wrongToken || r.Header.Get(proto.HeaderNodeToken) != tok
		_, _ = io.WriteString(w, r.URL.Path+"?"+r.URL.RawQuery)
	}))
	one.addSandbox("sb1", "a")
	var got string
	eventually(t, "the second replica knows who has the node", func() bool {
		rec := two.call(t.Context(), "a", "GET", "/v1/sandboxes/sb1/files?path=x", "")
		got = rec.Body.String()
		return rec.Code == 200
	})
	if got != "/internal/v1/sandboxes/sb1/guest/v1/files?path=x" {
		t.Errorf("the node was asked for %s", got)
	}
	if leaked || wrongToken {
		t.Errorf("the node got a secret of the gateway: %v, or a wrong token: %v", leaked, wrongToken)
	}

	// Without the replica that has the tunnels the node isn't reached, and that
	// is no reason to give up on it.
	one.Close()
	two.wantFailure(503, "a", "GET", "/v1/sandboxes/sb1/files?path=x", "")
}

// Nobody without the secret of the cluster gets anything on the socket.
func TestRelayRefusals(t *testing.T) {
	s := newReplica(t, store.NewMemory(), "r1", nil)
	calls := 0
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(204) }))
	v := s.viewers.add("sb1")
	ask := func(method, path, secret string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://relay"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(headerClusterSecret, secret)
		tr := unixTransport(s.relayAddr)
		defer tr.CloseIdleConnections()
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, secret := range []string{"", "cluster-secret-of-the-test"} {
		for _, path := range []string{"/relay/n1/internal/v1/sandboxes", peerViewers + "sb1", "/"} {
			if code := ask("POST", path, secret); code != 401 {
				t.Errorf("%s with secret %q: %d", path, secret, code)
			}
		}
	}
	select {
	case <-v.closed:
		t.Error("a viewer was closed without the secret")
	default:
	}
	for path, want := range map[string]int{
		"/": 404, "/v1/sandboxes": 404, "/relay/n1": 404, "/relay//x": 404, peerViewers + "sb1": 404,
		"/relay/n2/internal/v1/sandboxes": 503, "/relay/n1/internal/v1/sandboxes": 204,
	} {
		if code := ask("GET", path, s.clusterSecret); code != want {
			t.Errorf("GET %s: %d, want %d", path, code, want)
		}
	}
	if calls != 1 {
		t.Errorf("the node was asked %d times, want 1", calls)
	}
	if code := ask("POST", peerViewers+"sb1", s.clusterSecret); code != 204 {
		t.Errorf("close the viewers: %d", code)
	}
	select {
	case <-v.closed:
	default:
		t.Error("the viewer is still there")
	}
}

// A token that rotates through one replica is the one the others use next.
func TestTokenRotatedOnAnotherReplica(t *testing.T) {
	st := store.NewMemory()
	one, two := newReplica(t, st, "r1", nil), newReplica(t, st, "r2", nil)
	old := one.register("n1", "http://127.0.0.1:1")
	two.nodes.put(two.newNodeConn("n1", old, "http://127.0.0.1:1"))
	if err := st.RequestNodeTokenRotation(t.Context(), "n1"); err != nil {
		t.Fatal(err)
	}
	tok := decode[proto.HeartbeatResponse](t, one.nodeCall("POST", "n1/heartbeat", old, "{}", "").Body.String()).NodeToken
	// The node may ask the other replica next: it knows the same pending token.
	if again := decode[proto.HeartbeatResponse](t, two.nodeCall("POST", "n1/heartbeat", old, "{}", "").Body.String()).NodeToken; tok == "" || again != tok {
		t.Fatal("the replicas gave the node two tokens")
	}
	if rec := one.nodeCall("POST", "n1/heartbeat", tok, "{}", ""); rec.Code != 204 {
		t.Fatalf("heartbeat with the new token: %d %s", rec.Code, rec.Body)
	}
	two.syncNodes()
	nc, ok := two.nodes.get("n1")
	if !ok || nc.getToken() != tok {
		t.Error("the other replica doesn't call the node with its new token")
	}
	if rec := two.nodeCall("POST", "n1/heartbeat", old, "{}", ""); rec.Code != 404 {
		t.Errorf("the old token still works: %d", rec.Code)
	}
}

// deskReplica is a deskServer on one of the replicas of st.
func deskReplica(t *testing.T, st store.Store, id string, node *deskNode) *deskServer {
	s := &deskServer{testServer: newReplica(t, st, id, nil), node: node}
	s.nodes.put(newNodeConn("n1", "tok", serveNode(t, node)))
	s.gw = httptest.NewServer(s.Handler())
	t.Cleanup(s.gw.Close)
	return s
}

// Revoking the links of a desktop ends the viewers on all the replicas. One that
// can't be told doesn't stop the others.
func TestRevokedLinksOnOtherReplicas(t *testing.T) {
	st := newBadStore()
	node := &deskNode{}
	one, two := deskReplica(t, st, "r1", node), deskReplica(t, st, "r2", node)
	now := time.Now()
	if err := st.UpsertNode(t.Context(), store.Node{ID: "n1", URL: "http://127.0.0.1:1", Runtime: "local", State: "ready", TokenHash: store.HashKey("tok"), LastHeartbeat: now}); err != nil {
		t.Fatal(err)
	}
	one.addDesk("sbdesk", "token", nil)
	eventually(t, "both replicas are on record", func() bool {
		l, err := st.Memory.ListReplicas(t.Context(), now.Add(-time.Minute))
		return err == nil && len(l) == 2
	})
	// One that died without a word, and one that never had a socket.
	for id, addr := range map[string]string{"dead": filepath.Join(t.TempDir(), "none"), "deaf": ""} {
		if err := st.Memory.RegisterReplica(t.Context(), store.Replica{ID: id, InternalAddr: addr, StartedAt: now, HeartbeatAt: now.Add(time.Hour)}, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/v1/sandboxes/sbdesk/desktop/stream"
	link := one.link("").URL
	here, there := one.mustWatch(link), two.mustWatch(link)
	one.want(204, "a", "DELETE", path, "")
	wantClosed(t, here, "revoked")
	wantClosed(t, there, "revoked")
	two.wantRefused(link)

	// The replicas can't be listed: the links are revoked all the same.
	link = one.link("").URL
	here = one.mustWatch(link)
	st.breaks("ListReplicas", 1)
	one.want(204, "a", "DELETE", path, "")
	wantClosed(t, here, "revoked")
	two.wantRefused(link)
	st.mend()

	// A revoke that isn't stored is none, and the client is told.
	link = one.link("").URL
	here = one.mustWatch(link)
	st.breaks("RevokeDesktopLinks", 1)
	one.wantFailure(503, "a", "DELETE", path, "")
	st.mend()
	if one.viewers.count("sbdesk") != 1 {
		t.Error("the viewer was closed though its link still works")
	}
	st.on("RevokeDesktopLinks", func(int) error { return store.ErrNotFound })
	one.want(404, "a", "DELETE", path, "")
	st.mend()
	here.Close(ws.CloseNormal, "")
}

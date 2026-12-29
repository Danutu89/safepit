package gateway

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

const relayTestSecret = "relay-test-secret-0123456789abcdef"

// networkReplica is a replica on st whose relay is on the network.
func networkReplica(t *testing.T, st store.Store, secret string, log *syncBuffer) *testServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, st, func(c *Config) {
		c.HA, c.ClusterSecret, c.RelayListener, c.RelayAdvertise = true, secret, ln, ln.Addr().String()
		if log != nil {
			c.Logger = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		}
	})
	return s
}

// rowOf waits for the row of s in the replicas table.
func rowOf(t *testing.T, st *store.Memory, s *testServer) store.Replica {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		list, err := st.ListReplicas(t.Context(), time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range list {
			if r.ID == s.replicaID {
				return r
			}
		}
	}
	t.Fatal("the replica has no row")
	return store.Replica{}
}

func TestNetworkRelayRefusesToStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	weak := relayTestSecret[:31]
	for name, c := range map[string]Config{
		"short secret": {ClusterSecret: weak, RelayListener: ln, RelayAdvertise: "gw:1"},
		"wildcard":     {ClusterSecret: relayTestSecret, RelayListener: ln, RelayAdvertise: "0.0.0.0:1"},
		"no listener":  {ClusterSecret: relayTestSecret, RelayAdvertise: "gw:1"},
	} {
		c.Store, c.HA = store.NewMemory(), true
		s, err := New(c)
		if err == nil {
			s.Close()
			t.Errorf("%s: started", name)
		} else if strings.Contains(err.Error(), weak) {
			t.Errorf("%s: the error shows the secret: %v", name, err)
		}
	}
}

// One replica tells another over the network, and only with the same secret.
func TestNetworkRelayCalls(t *testing.T) {
	st := store.NewMemory()
	log := &syncBuffer{}
	a, b := networkReplica(t, st, relayTestSecret, log), networkReplica(t, st, relayTestSecret, log)
	row := rowOf(t, st, a)
	if !strings.HasPrefix(row.InternalAddr, "tls://127.0.0.1:") {
		t.Fatalf("address of a: %q", row.InternalAddr)
	}
	if !b.replicaReachable(t.Context(), row) {
		t.Fatal("b can't reach a")
	}
	v := a.viewers.add("sbdesk")
	b.closePeerViewers(t.Context(), "sbdesk")
	select {
	case <-v.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the viewer on the other replica is still there")
	}
	if code, err := b.tellReplica(t.Context(), row, http.MethodGet, "/v1/sandboxes"); err != nil || code != http.StatusNotFound {
		t.Errorf("the relay answers for the API: %d %v", code, err)
	}

	other := networkReplica(t, st, relayTestSecret+"x", log)
	if other.replicaReachable(t.Context(), row) || a.replicaReachable(t.Context(), rowOf(t, st, other)) {
		t.Error("replicas with different secrets reach each other")
	}
	// The address of a, taken over by b.
	row.InternalAddr = rowOf(t, st, b).InternalAddr
	if b.replicaReachable(t.Context(), row) {
		t.Error("another replica passes for a")
	}
	for _, addr := range []string{"tls://", "tls://0.0.0.0:1", "tls://127.0.0.1"} {
		row.InternalAddr = addr
		if b.replicaReachable(t.Context(), row) || b.cachedRelayConn("n1", row) != nil {
			t.Errorf("address %q used", addr)
		}
	}
	logged := log.take()
	if !strings.Contains(logged, "relay to another replica failed") {
		t.Error("nothing says that the replicas can't reach each other")
	}
	if strings.Contains(logged, relayTestSecret) {
		t.Error("the log shows the cluster secret")
	}
}

// The header that authenticates on the Unix socket is worth nothing on the
// network, not even with the right secret.
func TestNetworkRelayIgnoresTheSecretHeader(t *testing.T) {
	s := networkReplica(t, store.NewMemory(), relayTestSecret, nil)
	for _, path := range []string{relayPing, peerViewers + "sb1", "/relay/n1/internal/v1/info"} {
		req, _ := http.NewRequest(http.MethodPost, "http://"+s.cfg.RelayAdvertise+path, nil)
		req.Header.Set(headerClusterSecret, relayTestSecret)
		c := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
		if resp, err := c.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode < 400 {
				t.Errorf("%s without TLS: %d", path, resp.StatusCode)
			}
		}
		// Past the listener, as if it had let the request in.
		w := httptest.NewRecorder()
		s.relayHandler().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a certificate: %d, want 401", path, w.Code)
		}
		if code := s.call(t.Context(), "a", http.MethodPost, path, "").Code; code != http.StatusNotFound {
			t.Errorf("%s on the public API: %d, want 404", path, code)
		}
	}
}

// A replica without a row is dropped only once it doesn't answer: one that shuts
// down deletes its row before its last requests end.
func TestDropDeadPeers(t *testing.T) {
	st := store.NewMemory()
	a, b := networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil)
	row := rowOf(t, st, a)
	if !b.replicaReachable(t.Context(), row) {
		t.Fatal("b can't reach a")
	}
	nc := b.cachedRelayConn("n1", row)
	b.baseCancel() // its own loop would write to the table and drop peers too
	b.wg.Wait()
	b.replicaStore = store.NewMemory() // a table in which a has no row
	state := func() (peers, conns int) {
		b.relayMu.Lock()
		defer b.relayMu.Unlock()
		return len(b.relayPeers), len(b.relayConns)
	}
	b.dropDeadPeers(t.Context())
	if p, c := state(); p != 1 || c != 1 {
		t.Fatalf("a replica that answers was dropped: %d peers, %d connections", p, c)
	}
	a.Close()
	b.dropDeadPeers(t.Context())
	if p, c := state(); p != 0 || c != 0 {
		t.Fatalf("a dead replica was kept: %d peers, %d connections", p, c)
	}
	nc.peer.mu.Lock()
	defer nc.peer.mu.Unlock()
	if len(nc.peer.conns) != 0 {
		t.Errorf("%d connections to it are open", len(nc.peer.conns))
	}
}

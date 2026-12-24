package gateway

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// A node opens its parked tunnels at the same time. On a replica that has not
// seen the node yet they must all land in one pool: a tunnel left in a
// replaced pool looks parked to the node and is never used.
func TestConcurrentFirstTunnelsShareOnePool(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.routeStore, s.replicaStore, s.replicaID = st, st, "r1"
	s.ha = true
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	const tunnels = 8
	for round := range 30 {
		id := fmt.Sprintf("n%d", round)
		if err := st.UpsertNode(t.Context(), store.Node{ID: id, State: "ready", TokenHash: store.HashKey("tok"), LastHeartbeat: time.Now()}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range tunnels {
			c, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				fmt.Fprintf(c, "GET /internal/v1/nodes/%s/tunnel HTTP/1.1\r\nHost: api.test.local\r\nAuthorization: Bearer tok\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", id, tunnelUpgrade)
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
					t.Errorf("tunnel: %v %v", resp, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		nc, ok := s.nodes.get(id)
		if !ok {
			t.Fatal("node not connected")
		}
		deadline := time.Now().Add(time.Second)
		for len(nc.pool) < tunnels && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := len(nc.pool); got != tunnels {
			t.Fatalf("round %d: %d of %d tunnels usable", round, got, tunnels)
		}
	}
}

// A tunnel that arrives while its nodeConn is being replaced is refused, so
// the node dials again instead of parking it for nobody.
func TestClosedNodeConnRefusesTunnels(t *testing.T) {
	nc := newNodeConn("n1", "tok", "")
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	if !nc.park(c1) {
		t.Fatal("open nodeConn refused a tunnel")
	}
	nc.close()
	if nc.park(c2) {
		t.Fatal("closed nodeConn accepted a tunnel")
	}
}

// A request that waits for a tunnel stops waiting when its nodeConn is closed
// (the node was revoked, or registered again): nobody parks there any more.
func TestCloseWakesRequestsWaitingForATunnel(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: "n1", State: "ready", TokenHash: store.HashKey("tok"), LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	nc := s.newNodeConn("n1", "tok", "")
	s.nodes.put(nc)
	s.addSandbox("sb1", "a")

	type answer struct {
		code int
		body string
	}
	const requests = 3
	got := make(chan answer, requests)
	for range requests {
		go func() {
			rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes/sb1/exec", `{"shell":"true"}`)
			got <- answer{rec.Code, rec.Body.String()}
		}()
	}
	for deadline := time.Now().Add(5 * time.Second); nc.waiting.Load() < requests; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d requests wait for a tunnel", nc.waiting.Load(), requests)
		}
	}
	nc.close()
	nc.close() // a second close is harmless
	for range requests {
		select {
		case a := <-got:
			if a.code != http.StatusServiceUnavailable || !strings.Contains(a.body, "not connected") {
				t.Errorf("answer after close: %d %s, want 503 not connected", a.code, a.body)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a request still waits for a tunnel of a closed nodeConn")
		}
	}
	// The same for a request that got hold of the nodeConn just before.
	start := time.Now()
	if _, err := nc.take(t.Context()); !errors.Is(err, errNoTunnel) || time.Since(start) > time.Second {
		t.Fatalf("take on a closed nodeConn: %v after %s", err, time.Since(start))
	}
}

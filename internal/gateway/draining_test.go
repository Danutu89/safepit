package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func get(s *testServer, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestReadyzSaysThatAReplicaDrains(t *testing.T) {
	st := store.NewMemory()
	a, b := networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil)
	rowOf(t, st, a)
	rowOf(t, st, b)
	if w := get(a, "/readyz"); w.Code != http.StatusOK || w.Header().Get("Connection") != "" {
		t.Errorf("before: %d %v", w.Code, w.Header())
	}
	if !a.StartDraining(t.Context(), "") {
		t.Error("the other replica is not seen")
	}
	if w := get(a, "/readyz"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"draining"`) {
		t.Errorf("draining: %d %s", w.Code, w.Body)
	}
	// It still serves, and its clients go elsewhere with their next connection.
	if w := get(a, "/healthz"); w.Code != http.StatusOK || w.Header().Get("Connection") != "close" {
		t.Errorf("/healthz while draining: %d %v", w.Code, w.Header())
	}
	if !rowOf(t, st, a).Draining || rowOf(t, st, b).Draining {
		t.Error("the rows don't say which one drains")
	}
	if b.StartDraining(t.Context(), "") {
		t.Error("one that drains takes nobody's place")
	}
	// A row that was lost comes back with the mark.
	if err := st.DeleteReplica(t.Context(), a.replicaID); err != nil {
		t.Fatal(err)
	}
	a.registerReplica(t.Context())
	if !rowOf(t, st, a).Draining {
		t.Error("the new row forgot that the replica drains")
	}
}

// A replica that drains is used for a node only while no other one has it, and is
// not taken for dead.
func TestRoutesOfADrainingReplica(t *testing.T) {
	st := store.NewMemory()
	a, b, c := networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil)
	routes := func(s *testServer, conns int) {
		t.Helper()
		rowOf(t, st, s)
		// Its own loop would write that it has none.
		s.routesSyncMu.Lock()
		t.Cleanup(s.routesSyncMu.Unlock)
		if err := st.ReplaceNodeRoutes(t.Context(), s.replicaID, map[string]int{"n1": conns}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	routes(a, 4)
	a.StartDraining(t.Context(), "")
	nc := c.relayConnFor(t.Context(), "n1", true)
	if nc == nil || nc.peer.id != a.replicaID {
		t.Fatal("the only way to the node is not used")
	}
	if c.relayConnFor(t.Context(), "n1", false) != nil || c.stayingRelay(t.Context(), "n1") != nil {
		t.Error("a replica that drains counts as one that stays")
	}
	routes(b, 0)
	if nc := c.relayConnFor(t.Context(), "n1", true); nc == nil || nc.peer.id != b.replicaID {
		t.Error("something new goes to the replica that drains")
	}
	c.dropDeadPeers(t.Context())
	c.relayMu.Lock()
	defer c.relayMu.Unlock()
	if len(c.relayPeers) != 2 {
		t.Errorf("%d peers, want both", len(c.relayPeers))
	}
}

// A request that already waits for a tunnel when they are given up goes through
// the replica that has the node now, with its whole body.
func TestRequestsMoveWithTheNode(t *testing.T) {
	st := store.NewMemory()
	a, b := networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil)
	rowOf(t, st, a)
	rowOf(t, st, b)
	mine := a.newNodeConn("n1", "tok", "")
	a.nodes.put(mine)

	// The node, with one tunnel to b.
	theirs := b.newNodeConn("n1", "tok", "")
	b.nodes.put(theirs)
	gw, n := net.Pipe()
	t.Cleanup(func() { gw.Close(); n.Close() })
	got := make(chan string, 1)
	go func() {
		if _, err := io.ReadFull(n, make([]byte, 1)); err != nil { // it is taken
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got <- r.URL.Path + " " + string(body)
			io.WriteString(w, "{}")
		})}
		srv.Serve(&onePipe{conn: n, done: t.Context().Done()})
	}()

	answered := make(chan error, 1)
	body := strings.Repeat("x", 100<<10)
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), "POST", mine.base+"/internal/v1/thing", io.NopCloser(bytes.NewReader([]byte(body))))
		resp, err := mine.client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		answered <- err
	}()
	for mine.waiting.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	a.StartDraining(t.Context(), "")
	a.HandOver(t.Context(), true)
	time.Sleep(3 * moveNodesEvery) // nobody has the node: the request has to wait
	select {
	case err := <-answered:
		t.Fatalf("answered while no replica has the node: %v", err)
	default:
	}
	if !theirs.park(gw) {
		t.Fatal("not parked")
	}
	b.noteTunnel("n1")
	select {
	case s := <-got:
		if s != "/internal/v1/thing "+body {
			t.Errorf("the node got %d bytes: %.60s", len(s), s)
		}
	case err := <-answered:
		t.Fatalf("answered before the node got it: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the request never came")
	}
	if err := <-answered; err != nil {
		t.Error(err)
	}
	if !mine.isClosed() || !a.refusesTunnel("n1") {
		t.Error("the replica that leaves keeps the node")
	}
}

type onePipe struct {
	conn net.Conn
	done <-chan struct{}
}

func (l *onePipe) Accept() (net.Conn, error) {
	if c := l.conn; c != nil {
		l.conn = nil
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *onePipe) Close() error   { return nil }
func (l *onePipe) Addr() net.Addr { return &net.UnixAddr{} }

// Until another replica has the node, the one that leaves is the way to it.
func TestAReplicaLeavesAfterItsNodes(t *testing.T) {
	st := store.NewMemory()
	a, b := networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil)
	rowOf(t, st, a)
	rowOf(t, st, b)
	tunnel := func(s *testServer) {
		t.Helper()
		nc := s.newNodeConn("n1", "tok", "")
		s.nodes.put(nc)
		gw, n := net.Pipe()
		t.Cleanup(func() { gw.Close(); n.Close() })
		if !nc.park(gw) {
			t.Fatal("not parked")
		}
		s.noteTunnel("n1")
	}
	tunnel(a)
	a.StartDraining(t.Context(), "")
	a.HandOver(t.Context(), true)
	left := make(chan struct{})
	go func() { a.LeaveCluster(t.Context()); close(left) }()
	select {
	case <-left:
		t.Fatal("it left with the only way to the node")
	case <-time.After(5 * moveNodesEvery):
	}
	if b.relayConnFor(t.Context(), "n1", true) == nil {
		t.Fatal("the node can't be reached")
	}
	tunnel(b)
	select {
	case <-left:
	case <-time.After(10 * time.Second):
		t.Fatal("it does not leave once another one has the node")
	}
}

// The node in the process of the replica can't dial another one: its tunnels stay.
func TestTheOwnNodeIsNotMoved(t *testing.T) {
	st := store.NewMemory()
	a, b := networkReplica(t, st, relayTestSecret, nil), networkReplica(t, st, relayTestSecret, nil)
	rowOf(t, st, b)
	own, other := a.newNodeConn("own", "t", ""), a.newNodeConn("other", "t", "")
	for _, nc := range []*nodeConn{own, other} {
		a.nodes.put(nc)
		for range 3 {
			c, d := net.Pipe()
			t.Cleanup(func() { c.Close(); d.Close() })
			nc.park(c)
		}
	}
	a.StartDraining(t.Context(), "own")
	a.HandOver(t.Context(), true)
	for end := time.Now().Add(5 * time.Second); len(other.pool) > 1 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if len(own.pool) != 3 || len(other.pool) != 1 {
		t.Errorf("parked: %d of its own node, want 3, and %d of another, want 1 until it is elsewhere", len(own.pool), len(other.pool))
	}
	if a.refusesTunnel("own") || !a.refusesTunnel("other") {
		t.Error("it takes tunnels of the wrong node")
	}
}

// The lease goes at once, not with the process, and the replica that drains
// doesn't take it again.
func TestHandOverGivesUpTheLease(t *testing.T) {
	st := store.NewMemory()
	a := networkReplica(t, st, relayTestSecret, nil)
	for end := time.Now().Add(5 * time.Second); !a.IsLeader(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nobody leads")
		}
	}
	a.StartDraining(t.Context(), "")
	a.HandOver(t.Context(), false)
	if ok, err := st.AcquireLease(t.Context(), reaperLeaseName, "next", time.Minute, time.Now()); err != nil || !ok || a.IsLeader() {
		t.Errorf("the lease is not free: %v %v", ok, err)
	}
	if a.LeaveCluster(t.Context()); a.keepCtx.Err() == nil {
		t.Error("the row would come back")
	}
	if l, _ := st.ListReplicas(t.Context(), time.Time{}); len(l) != 0 {
		t.Errorf("rows left: %+v", l)
	}
}

// What drains for hours still ends the connections of owners that are suspended.
func TestADrainingReplicaCutsSuspendedOwners(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, func(c *Config) { c.OwnerCheck = 5 * time.Millisecond })
	cut := make(chan struct{})
	var once sync.Once // each check of the owner cuts again, as a cancel may be called again
	defer s.conns.add("a", func() { once.Do(func() { close(cut) }) })()
	s.StartDraining(t.Context(), "")
	s.HandOver(t.Context(), false)
	s.suspend("a")
	select {
	case <-cut:
	case <-time.After(5 * time.Second):
		t.Error("its connection is still open")
	}
}

func TestOpenKinds(t *testing.T) {
	var s Server
	for _, c := range []struct {
		method, path string
		preview      bool
		port         int
		want         string
		command      bool
	}{
		{"POST", "/v1/sandboxes/x/exec", false, 0, openset.Exec, true},
		{"GET", "/v1/sandboxes/x/pty", false, 0, openset.Terminal, false},
		{"GET", "/v1/sandboxes/x/tunnel/22", false, 0, openset.Tunnel, false},
		{"POST", "/mcp/x", false, 0, openset.Other, true},
		{"GET", "/v1/sandboxes/x/files", false, 0, openset.Other, false},
		{"POST", "/v1/sandboxes/x/exec", true, 80, openset.Preview, false},
		{"GET", streamPath + "t/websockify", true, proto.DesktopPort, openset.Desktop, false},
		{"POST", "/internal/v1/nodes/n/heartbeat", false, 0, "", false},
	} {
		done := s.opened(httptest.NewRequest(c.method, c.path, nil), c.preview, c.port)
		if open := s.Open(); c.want == "" && len(open) != 0 || c.want != "" && open[c.want] != 1 {
			t.Errorf("%s %s: %v, want %q", c.method, c.path, open, c.want)
		}
		over, cancel := context.WithCancel(t.Context())
		cancel()
		if waits := errors.Is(s.WaitCommands(over), context.Canceled); waits != c.command {
			t.Errorf("%s %s: waited for as a command: %v", c.method, c.path, waits)
		}
		done()
		if len(s.Open()) != 0 {
			t.Errorf("%s %s: still open after its end", c.method, c.path)
		}
	}
	if err := s.WaitClosed(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestDrainingNodesGetNothingNew(t *testing.T) {
	now := time.Now()
	nodes := []store.Node{{ID: "a", State: proto.NodeDraining, LastHeartbeat: now}, {ID: "b", State: "ready", LastHeartbeat: now}}
	if n, err := Pick(nodes, placing{}, loadOf("b", 9), nil, now); err != nil || n.ID != "b" {
		t.Errorf("picked %q %v", n.ID, err)
	}
	if n := adminNode(nodes[0], store.NodeLoad{}, now); n.State != proto.NodeDraining {
		t.Errorf("shown as %q", n.State)
	}
	if n := adminNode(nodes[0], store.NodeLoad{}, now.Add(time.Hour)); n.State != proto.NodeOffline {
		t.Errorf("gone, and shown as %q", n.State)
	}
}

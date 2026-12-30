package gateway

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// farNode is a node behind tunnels that makes and shows sandboxes which don't
// exist. As the real one, it opens another tunnel for each that is taken.
type farNode struct {
	t       *testing.T
	url     string // of the gateway
	id, tok string
	mu      sync.Mutex
	conns   map[net.Conn]bool // those it has open
	dead    bool
	made    []string // sandboxes it was asked to make
}

func newFarNode(t *testing.T, s *testServer, url, id string, tunnels int) *farNode {
	n := &farNode{t: t, url: url, id: id, tok: s.register(id, ""), conns: map[net.Conn]bool{}}
	t.Cleanup(n.die)
	for range tunnels {
		n.open()
	}
	return n
}

func (n *farNode) open() {
	c, err := net.Dial("tcp", strings.TrimPrefix(n.url, "http://"))
	if err != nil {
		return
	}
	n.mu.Lock()
	n.conns[c] = true
	dead := n.dead
	n.mu.Unlock()
	if dead {
		c.Close()
		return
	}
	_, _ = io.WriteString(c, "GET /internal/v1/nodes/"+n.id+"/tunnel HTTP/1.1\r\nHost: api.test.local\r\nAuthorization: Bearer "+n.tok+
		"\r\nConnection: Upgrade\r\nUpgrade: "+tunnelUpgrade+"\r\n\r\n")
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return
	}
	go func() {
		defer c.Close()
		if _, err := r.ReadByte(); err != nil {
			return
		}
		go n.open()
		for {
			req, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			var in proto.NodeCreateRequest
			_ = json.NewDecoder(req.Body).Decode(&in)
			if req.Method == http.MethodPost && req.URL.Path == "/internal/v1/sandboxes" {
				n.mu.Lock()
				n.made = append(n.made, in.ID)
				n.mu.Unlock()
			}
			rec := httptest.NewRecorder()
			writeJSON(rec, http.StatusOK, proto.NodeSandbox{ID: in.ID, State: proto.StateRunning, Runtime: "local"})
			res := rec.Result()
			res.ContentLength = int64(rec.Body.Len())
			if res.Write(c) != nil {
				return
			}
		}
	}()
}

// die is what the gateway sees of a node whose process ended.
func (n *farNode) die() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dead = true
	for c := range n.conns {
		c.Close()
	}
}

func (n *farNode) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.made)
}

// nodesServer is a gateway with a loop of its own, and its address.
func nodesServer(t *testing.T) (*testServer, string) {
	st := store.NewMemory()
	s := newTestServer(t, st, func(c *Config) { c.JoinToken = "join" })
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(hs.Close)
	return s, hs.URL
}

// parked waits until the gateway has n tunnels of the node id.
func (s *testServer) parked(id string, n int) *nodeConn {
	s.t.Helper()
	nc, ok := s.nodes.get(id)
	if !ok {
		s.t.Fatalf("%s is not registered", id)
	}
	for deadline := time.Now().Add(5 * time.Second); len(nc.pool) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("%s has %d tunnels parked, want %d", id, len(nc.pool), n)
		}
	}
	return nc
}

// A node that left has the fewest sandboxes, and its last heartbeat is fresh for
// another 30 s. New sandboxes go to those that are still there.
func TestCreatesAvoidANodeThatLeft(t *testing.T) {
	s, url := nodesServer(t)
	full := newFarNode(t, s, url, "n1", 4)
	empty := newFarNode(t, s, url, "n2", 4)
	s.parked("n1", 4)
	s.parked("n2", 4)
	s.addSandbox("sb1", "a") // on n1
	s.addSandbox("sb2", "a")
	s.addSandbox("sb3", "a")

	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`); rec.Code != http.StatusCreated || empty.count() != 1 {
		t.Fatalf("before: %d %s, %d made on the emptier node", rec.Code, rec.Body, empty.count())
	}
	nc := s.parked("n2", 4)
	empty.die()
	for range 4 { // the news takes a moment
		c := <-nc.pool
		eventually(t, "a tunnel ends with its node", func() bool { return tunnelEnded(c) })
		nc.pool <- c
	}
	for i := range 6 {
		start := time.Now()
		rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %d after its node left: %d %s after %s", i, rec.Code, rec.Body, time.Since(start))
		}
	}
	if full.count() != 6 {
		t.Errorf("%d of 6 made on the node that is there", full.count())
	}
}

// Only when no other node fits is one that left worth the wait: it may be back
// in time, as before.
func TestCreateWaitsForTheOnlyNode(t *testing.T) {
	s, url := nodesServer(t)
	n := newFarNode(t, s, url, "n1", 1)
	nc := s.parked("n1", 1)
	n.die()
	for deadline := time.Now().Add(5 * time.Second); !nc.away(); nc.look() {
		if time.Now().After(deadline) {
			t.Fatal("a node that ended all its tunnels is not away")
		}
	}
	time.AfterFunc(100*time.Millisecond, func() {
		n.mu.Lock()
		n.dead = false
		n.mu.Unlock()
		n.open()
	})
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if nc.away() || nc.gone() {
		t.Error("it is back, and still counts as away")
	}
}

// parkTCP parks one real tunnel and returns the node's end.
func parkTCP(t *testing.T, nc *nodeConn) net.Conn {
	t.Helper()
	node, c := tcpPair(t)
	if !nc.park(c) {
		t.Fatal("not parked")
	}
	return node
}

func tcpPair(t *testing.T) (dialed, accepted net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dialed, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	accepted, err = ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dialed.Close(); accepted.Close() })
	return dialed, accepted
}

// emptyFor makes nc one that has had no tunnel for d.
func (nc *nodeConn) emptyFor(d time.Duration) {
	nc.look()
	nc.parkMu.Lock()
	defer nc.parkMu.Unlock()
	nc.emptySince = time.Now().Add(-d)
}

// A node whose tunnels are all in use is a busy one, not one that left, and a
// new tunnel says so at any time.
func TestBusyNodeIsNotAway(t *testing.T) {
	nc := newNodeConn("n1", "tok", "")
	for range 4 {
		parkTCP(t, nc)
	}
	if nc.look() || nc.away() || len(nc.pool) != 4 {
		t.Fatalf("with four tunnels: away %v, %d parked", nc.away(), len(nc.pool))
	}
	for range 4 {
		if _, err := nc.take(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if nc.look() || nc.away() || nc.gone() {
		t.Fatal("away with all its tunnels in use")
	}
	nc.emptyFor(goneAfter - time.Second) // the next ones take their time, on a slow link
	if nc.look() || nc.away() || nc.gone() {
		t.Fatal("away before goneAfter")
	}
	nc.emptyFor(goneAfter)
	if !nc.away() || !nc.gone() {
		t.Fatal("no tunnel for goneAfter, and not gone")
	}
	node := parkTCP(t, nc)
	if nc.away() || nc.gone() {
		t.Fatal("still away with a tunnel")
	}
	// Three of four end: it is there. All four: it left.
	last := parkTCP(t, nc)
	node.Close()
	for deadline := time.Now().Add(5 * time.Second); len(nc.pool) != 1; nc.look() {
		if time.Now().After(deadline) {
			t.Fatal("an ended tunnel is still parked")
		}
	}
	if nc.away() {
		t.Fatal("away with one tunnel left")
	}
	last.Close()
	for deadline := time.Now().Add(5 * time.Second); !nc.away(); nc.look() {
		if time.Now().After(deadline) {
			t.Fatal("not away without a tunnel")
		}
	}
	if nc.gone() {
		t.Fatal("gone at once: it may be reconnecting")
	}
}

// With TLS a node that leaves in order says goodbye first, and one that is
// killed doesn't. Nothing is read from a tunnel that is still good.
func TestEndedTLSTunnels(t *testing.T) {
	hs := httptest.NewTLSServer(nil)
	defer hs.Close()
	for _, how := range []string{"in order", "killed"} {
		raw, c := tcpPair(t)
		gw := tls.Server(c, &tls.Config{Certificates: hs.TLS.Certificates})
		node := tls.Client(raw, &tls.Config{InsecureSkipVerify: true})
		done := make(chan error, 1)
		go func() { done <- node.Handshake() }()
		if err := gw.Handshake(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		parked := &bufConn{Conn: gw}
		if tunnelEnded(parked) {
			t.Fatal("ended while both are there")
		}
		if how == "in order" {
			node.Close()
		} else {
			raw.Close()
		}
		for deadline := time.Now().Add(5 * time.Second); !tunnelEnded(parked); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not seen", how)
			}
		}
	}
	a, b := net.Pipe()
	defer a.Close()
	b.Close()
	if tunnelEnded(a) {
		t.Error("a connection that is no TCP can't be judged")
	}
}

// What a client gets of a sandbox on a node that is gone is what it gets after
// a wait in vain: the record.
func TestGetOfASandboxOnANodeThatIsGone(t *testing.T) {
	s, _ := nodesServer(t)
	s.register("n1", "")
	s.addSandbox("sb1", "a")
	nc := s.parked("n1", 0)

	node := parkTCP(t, nc)
	go func() { // it is asked, and leaves without an answer
		_, _ = node.Read(make([]byte, 1))
		node.Close()
	}()
	was := s.call(t.Context(), "a", "GET", "/v1/sandboxes/sb1", "")
	nc.emptyFor(goneAfter)
	start := time.Now()
	now := s.call(t.Context(), "a", "GET", "/v1/sandboxes/sb1", "")
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("answered after %s", d)
	}
	if now.Code != http.StatusOK || now.Code != was.Code || now.Body.String() != was.Body.String() {
		t.Errorf("%d %s\nwant, as without an answer of the node:\n%d %s", now.Code, now.Body, was.Code, was.Body)
	}
	if sb, err := s.cfg.Store.GetSandbox(t.Context(), "sb1"); err != nil || sb.State != proto.StateRunning {
		t.Errorf("the record: %+v %v", sb, err)
	}
}

// A node's tunnels may all have come to the other replica, after those here
// ended: it is not away. Once it leaves that one too, it is on both.
func TestNodeOfAnotherReplicaIsNotAway(t *testing.T) {
	st := store.NewMemory()
	one, two := newReplica(t, st, "r1", nil), newReplica(t, st, "r2", nil)
	one.register("n1", "")
	here := one.parked("n1", 0)
	here.emptyFor(goneAfter)
	if !one.nodeAway(t.Context(), "n1") {
		t.Fatal("no replica has a tunnel, and it is not away")
	}

	there := two.newNodeConn("n1", here.getToken(), "")
	two.nodes.put(there)
	node := parkTCP(t, there)
	two.noteTunnel("n1")
	if one.nodeAway(t.Context(), "n1") || two.nodeAway(t.Context(), "n1") {
		t.Fatal("away, though one of the replicas has a tunnel")
	}
	if nc, err := one.resolveNode(t.Context(), "n1"); err != nil || nc == here || nc.gone() {
		t.Fatalf("%v: not the way over the other replica", err)
	}

	node.Close()
	eventually(t, "the first replica hears that the node left", func() bool { return one.nodeAway(t.Context(), "n1") })
}

// look takes the parked tunnels out for a moment. Requests and new tunnels that
// come meanwhile lose nothing by it.
func TestLookLosesNoTunnel(t *testing.T) {
	nc := newNodeConn("n1", "tok", "")
	const tunnels = 200
	var taken atomic.Int32
	stop := make(chan struct{})
	var looks, takes sync.WaitGroup
	for range 4 {
		looks.Add(1)
		go func() {
			defer looks.Done()
			for {
				select {
				case <-stop:
					return
				default:
					nc.look()
				}
			}
		}()
	}
	for range tunnels {
		takes.Add(1)
		go func() {
			defer takes.Done()
			if _, err := nc.take(t.Context()); err == nil {
				taken.Add(1)
			}
		}()
	}
	for range tunnels {
		_, c := tcpPair(t)
		for !nc.park(c) {
			time.Sleep(time.Millisecond)
		}
	}
	takes.Wait()
	close(stop)
	looks.Wait()
	if n := int(taken.Load()); n != tunnels || len(nc.pool) != 0 {
		t.Errorf("%d of %d taken, %d left", n, tunnels, len(nc.pool))
	}
}

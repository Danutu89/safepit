package node

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// burstGateway is the gateway's end of a node's tunnels. It answers a dialed
// tunnel only when the test says so.
type burstGateway struct {
	t      *testing.T
	dialed chan net.Conn // not answered yet
	dials  atomic.Int32
	down   atomic.Bool
}

func newBurstGateway(t *testing.T, idle int) *burstGateway {
	g := &burstGateway{t: t, dialed: make(chan net.Conn, 1024)}
	n := joiningNode(t)
	n.installTokens("t", "")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go n.tunnelPool(ctx, JoinConfig{GatewayURL: "http://gateway", handshake: time.Minute, Dial: func(context.Context) (net.Conn, error) {
		g.dials.Add(1)
		if g.down.Load() {
			return nil, errors.New("connection refused")
		}
		node, gw := net.Pipe()
		g.dialed <- gw
		return node, nil
	}}, idle)
	return g
}

// park answers the next dialed tunnel.
func (g *burstGateway) park() net.Conn {
	g.t.Helper()
	select {
	case c := <-g.dialed:
		g.t.Cleanup(func() { c.Close() })
		if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
			g.t.Fatal(err)
		}
		if _, err := io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+TunnelUpgrade+"\r\n\r\n"); err != nil {
			g.t.Fatal(err)
		}
		return c
	case <-time.After(5 * time.Second):
		g.t.Fatal("the node opened no tunnel")
		return nil
	}
}

func (g *burstGateway) claim(c net.Conn, missing byte) {
	g.t.Helper()
	if _, err := c.Write([]byte{missing}); err != nil {
		g.t.Fatal(err)
	}
}

// wantDialing waits until exactly n tunnels wait for the gateway's answer.
func (g *burstGateway) wantDialing(n int) {
	g.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); len(g.dialed) < n && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // for one too many
	if got := len(g.dialed); got != n {
		g.t.Fatalf("%d tunnels are being opened, want %d", got, n)
	}
}

// A hundred requests at once must not wait for one replacement after another:
// the node opens at once what the gateway says is missing.
func TestBurstOpensMissingTunnelsAtOnce(t *testing.T) {
	const idle = 4
	g := newBurstGateway(t, idle)
	var parked []net.Conn
	for range idle {
		parked = append(parked, g.park())
	}
	g.wantDialing(0) // and the node has seen the answers

	g.claim(parked[0], 1) // what an older gateway always writes
	g.wantDialing(1)
	g.claim(parked[1], 97) // 96 requests wait, one tunnel is on its way
	g.wantDialing(97)
	g.claim(parked[2], 96) // on its way already: only the replacement is new
	g.wantDialing(98)

	// Each one that arrives is taken by a request, and opens nothing more than
	// what keeps the idle ones.
	for left := byte(96); left > 1; left-- {
		g.claim(g.park(), left)
	}
	for len(g.dialed) > 0 {
		g.park()
	}
	if got := g.dials.Load(); got > 96+3*idle {
		t.Errorf("%d tunnels opened for 98 requests", got)
	}
}

// However many the gateway misses, what is opening or parked has a limit.
func TestBurstHasACeiling(t *testing.T) {
	const idle = 4
	g := newBurstGateway(t, idle)
	var parked []net.Conn
	for range idle {
		parked = append(parked, g.park())
	}
	for _, c := range parked {
		g.claim(c, 255)
	}
	for deadline := time.Now().Add(5 * time.Second); len(g.dialed) < maxTunnels && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := len(g.dialed); got < maxTunnels || got > maxTunnels+idle {
		t.Errorf("%d tunnels are being opened, want about %d", got, maxTunnels)
	}
}

// A gateway that dies while it misses many tunnels is not dialed by all of them
// again and again, only by the idle ones, with their backoff.
func TestBurstEndsWithItsGateway(t *testing.T) {
	const idle = 4
	g := newBurstGateway(t, idle)
	first := g.park()
	for range idle - 1 {
		g.park()
	}
	g.wantDialing(0)
	g.claim(first, 101)
	g.wantDialing(101)
	g.down.Store(true)
	before := g.dials.Load()
	for len(g.dialed) > 0 {
		(<-g.dialed).Close()
	}
	time.Sleep(time.Second)
	if got := g.dials.Load() - before; got > 4*idle { // 150 ms, then 300 ms, ...
		t.Errorf("%d dials in a second after the gateway died", got)
	}
	g.down.Store(false)
	g.park()
}

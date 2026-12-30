package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// restartingGateway forgets its nodes, as one gateway does that restarts: their
// tunnels get 401 and their heartbeats 404 until they register again.
type restartingGateway struct {
	*httptest.Server
	mu                           sync.Mutex
	token                        string // of the last registration; "" = forgotten
	registered, beats, refusals  int
	refuseTunnels, refuseJoining bool
	tunnels                      chan string // the token of each that was opened
	open                         []net.Conn
}

func newRestartingGateway(t *testing.T, every time.Duration) *restartingGateway {
	g := &restartingGateway{tunnels: make(chan string, 1000)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/nodes/register", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.registered++
		if g.refuseJoining {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		g.token = fmt.Sprint("t", g.registered)
		_ = json.NewEncoder(w).Encode(proto.RegisterNodeResponse{NodeToken: g.token, HeartbeatIntervalMs: int(every / time.Millisecond)})
	})
	mux.HandleFunc("POST /internal/v1/nodes/node1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.beats++
		if g.token == "" || r.Header.Get("Authorization") != "Bearer "+g.token {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /internal/v1/nodes/node1/tunnel", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		if g.token == "" || g.refuseTunnels || r.Header.Get("Authorization") != "Bearer "+g.token {
			g.refusals++
			g.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		tok := g.token
		g.mu.Unlock()
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		g.set(func() { g.open = append(g.open, c) })
		fmt.Fprintf(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", TunnelUpgrade)
		g.tunnels <- tok
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(func() { g.restart(false); g.Close() })
	return g
}

func (g *restartingGateway) counts() (registered, beats, refusals int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.registered, g.beats, g.refusals
}

func (g *restartingGateway) set(f func()) { g.mu.Lock(); defer g.mu.Unlock(); f() }

// restart cuts the tunnels and forgets the node. With refuse it doesn't register
// it again.
func (g *restartingGateway) restart(refuse bool) {
	g.set(func() {
		g.token, g.refuseJoining = "", refuse
		for _, c := range g.open {
			c.Close()
		}
		g.open = nil
	})
}

func (g *restartingGateway) join(t *testing.T) *Node {
	t.Helper()
	n := joiningNode(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	if err := n.Join(ctx, JoinConfig{GatewayURL: g.URL, JoinToken: "join", IdleTunnels: 4}); err != nil {
		t.Fatal(err)
	}
	return n
}

// wants waits for n tunnels with the token of the registration number reg.
func (g *restartingGateway) wants(t *testing.T, n, reg int) {
	t.Helper()
	for timeout := time.After(20 * time.Second); n > 0; {
		select {
		case tok := <-g.tunnels:
			if tok == fmt.Sprint("t", reg) {
				n--
			}
		case <-timeout:
			r, b, f := g.counts()
			t.Fatalf("%d tunnels missing after 20 s: %d registrations, %d heartbeats, %d tunnels refused", n, r, b, f)
		}
	}
}

// A gateway that restarted refuses the tunnels. The node registers again now,
// not with its next heartbeat, and once for all of them.
func TestRefusedTunnelsRegisterAgain(t *testing.T) {
	g := newRestartingGateway(t, time.Hour)
	g.join(t)
	g.wants(t, 4, 1)
	for i := range earlyBeats { // and also if it restarts again soon
		_, _, was := g.counts()
		g.restart(false)
		g.wants(t, 4, i+2)
		if r, _, f := g.counts(); r != i+2 || f == was {
			t.Errorf("%d registrations after %d restarts, %d tunnels refused", r, i+1, f-was)
		}
	}
}

// A gateway that goes on refusing the tunnels gets a few early heartbeats and
// then none, whether they register the node again or not.
func TestTunnelsRefusedForGood(t *testing.T) {
	for _, forgets := range []bool{false, true} {
		t.Run(fmt.Sprint("forgets=", forgets), func(t *testing.T) {
			t.Parallel()
			g := newRestartingGateway(t, time.Hour)
			g.refuseTunnels = true
			want := 1
			if forgets { // the heartbeats come to another gateway than the registrations
				want += earlyBeats
				h := g.Config.Handler
				g.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					h.ServeHTTP(w, r)
					if r.URL.Path == "/internal/v1/nodes/register" {
						g.set(func() { g.token = "" })
					}
				})
			}
			g.join(t)
			after := 0 // refusals when the last early heartbeat came
			for deadline := time.Now().Add(40 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				r, b, f := g.counts()
				if r > want || !forgets && b > earlyBeats { // a refused heartbeat is sent again with the token before
					t.Fatalf("%d registrations and %d heartbeats, want %d and %d", r, b, want, earlyBeats)
				}
				if r == want && b >= earlyBeats {
					if after == 0 {
						after = f
					}
					if f >= after+8 {
						return
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d registrations, %d heartbeats, %d tunnels refused", r, b, f)
				}
			}
		})
	}
}

// Who is refused for good, like a node that was revoked, is not woken again and
// again by its tunnels.
func TestEarlyBeats(t *testing.T) {
	const every = 10 * time.Second
	var e earlyBeat
	if e.wanted("old", "new", every) {
		t.Error("for a token that was replaced meanwhile")
	}
	if !e.wanted("a", "a", every) {
		t.Fatal("not for the first refusal")
	}
	e.paid = time.Time{}
	if e.wanted("a", "a", every) {
		t.Error("twice for a token that no heartbeat succeeded with")
	}
	for i := range earlyBeats {
		if tok := fmt.Sprint("b", i); !e.wanted(tok, tok, every) {
			t.Fatalf("not for the new token %d", i)
		}
	}
	e.turn = time.Now().Add(every / 2)
	if d := e.succeeded(every); d <= 0 || d > every/2 {
		t.Errorf("after an early one the next comes in %s, not when it was due", d)
	}
	e.turn = time.Now()
	if d := e.succeeded(every); d != every {
		t.Errorf("then the next comes in %s", d)
	}
	if e.wanted("c", "c", every) {
		t.Error("more than earlyBeats in a row")
	}
	e.paid = e.paid.Add(-every)
	if !e.wanted("c", "c", every) || e.wanted("d", "d", every) {
		t.Error("not one more after an interval")
	}
	for range 1000 {
		if d := spread(); d < 0 || d >= rejoinSpread {
			t.Fatalf("a wait of %s", d)
		}
	}
}

// A registration ends the pause of the tunnels that were refused before it.
func TestRegistrationEndsThePauseOfTheTunnels(t *testing.T) {
	g := newRestartingGateway(t, time.Hour)
	n := joiningNode(t)
	registered, paused := n.rejoin.next(), make(chan struct{})
	go func() {
		pause(t.Context(), time.Hour, registered)
		close(paused)
	}()
	if _, err := n.Register(t.Context(), JoinConfig{GatewayURL: g.URL, JoinToken: "join"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-paused:
	case <-time.After(10 * time.Second):
		t.Fatal("still paused")
	}
	select {
	case <-n.rejoin.next():
		t.Error("the next registration has come already")
	default:
	}
}

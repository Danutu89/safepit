package node

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
)

// A node that stops tells the gateway first (Leave), takes nothing new and lets
// commands finish (Drain), and then goes.

// leaveTimeout bounds the wait for a gateway to hear that the node leaves.
const leaveTimeout = 2 * time.Second

var errLeaving = errors.New("the node is stopping and takes nothing new: try again")

// leaving is how far a node is with that.
type leaving struct {
	mu       sync.Mutex
	saying   bool          // heartbeats say so
	told     chan struct{} // closed once a gateway answered one that did
	refusing bool

	tunnels map[*http.Server]net.Conn // those in use
}

// Open is what goes on in the sandboxes for clients, by kind (openset), with the
// connections that changed protocol, and what else the gateway has the node do.
func (n *Node) Open() map[string]int { return n.open.Open() }

// WaitClosed returns once nothing of Open is left, or the error of ctx. The last
// answer may still be on its way out.
func (n *Node) WaitClosed(ctx context.Context) error { return n.open.WaitClosed(ctx) }

// Leave tells the gateway that new sandboxes have to go elsewhere, and returns
// when it knows, or after leaveTimeout. The node still does everything.
func (n *Node) Leave(ctx context.Context) {
	n.leaving.mu.Lock()
	if n.leaving.told == nil {
		n.leaving.told = make(chan struct{})
	}
	n.leaving.saying = true
	told := n.leaving.told
	n.leaving.mu.Unlock()
	n.beatNow()
	t := time.NewTimer(leaveTimeout)
	defer t.Stop()
	select {
	case <-told:
	case <-t.C:
		n.log.WarnContext(ctx, "the gateway may not know that this node stops")
	case <-ctx.Done():
	}
}

// Drain has the node refuse what is new, and returns once the commands, and what
// else changes something, have ended, or with the error of ctx.
func (n *Node) Drain(ctx context.Context) error {
	n.leaving.mu.Lock()
	n.leaving.refusing = true
	n.leaving.mu.Unlock()
	return n.open.WaitCommands(ctx)
}

func (n *Node) isLeaving() bool {
	n.leaving.mu.Lock()
	defer n.leaving.mu.Unlock()
	return n.leaving.saying
}

// gatewayKnows is called when the gateway answered a heartbeat that said so.
func (n *Node) gatewayKnows() {
	n.leaving.mu.Lock()
	defer n.leaving.mu.Unlock()
	select {
	case <-n.leaving.told:
	default:
		close(n.leaving.told)
	}
}

// tracked counts what h serves, and refuses what is new once the node drains.
func (n *Node) tracked(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, command, begins := nodeRequest(r)
		if kind == "" {
			h.ServeHTTP(w, r)
			return
		}
		// Under the lock, so that Drain doesn't miss one that got in.
		n.leaving.mu.Lock()
		if begins && n.leaving.refusing {
			n.leaving.mu.Unlock()
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusServiceUnavailable, errLeaving)
			return
		}
		if begins && n.sleep.on() {
			n.leaving.mu.Unlock()
			w.Header().Set("Retry-After", "10")
			writeErr(w, http.StatusServiceUnavailable, errAllSleep)
			return
		}
		done := n.open.Begin(kind, command)
		n.leaving.mu.Unlock()
		defer done()
		h.ServeHTTP(w, r)
	})
}

// nodeRequest is what r is: its kind, "" for a mere look at the node or a
// sandbox; whether a stop waits for it; and whether it begins something. What a
// request under way may still need doesn't begin anything: the files and
// processes of a sandbox, and the end of one.
func nodeRequest(r *http.Request) (kind string, command, begins bool) {
	changes := r.Method != http.MethodGet && r.Method != http.MethodHead
	path, sandbox := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/")
	_, what, _ := strings.Cut(path, "/")
	if port, ok := strings.CutPrefix(what, "preview/"); sandbox && ok {
		port, _, _ = strings.Cut(port, "/")
		if port == strconv.Itoa(proto.DesktopPort) {
			return openset.Desktop, false, true
		}
		return openset.Preview, false, true
	}
	if guest, ok := strings.CutPrefix(what, "guest/v1/"); sandbox && ok {
		switch guest, _, _ = strings.Cut(guest, "/"); guest {
		case "exec":
			return openset.Exec, changes, true
		case "pty":
			return openset.Terminal, false, true
		case "tcp":
			return openset.Tunnel, false, true
		}
		return openset.Other, changes, false
	}
	if step, ok := strings.CutPrefix(what, "move/"); sandbox && ok {
		// What leaves this node, or ends a move, may still do so.
		return openset.Other, true, step != "out" && step != "settle"
	}
	if !changes {
		return "", false, false
	}
	return openset.Other, true, r.Method == http.MethodPost
}

// serveTunnel serves the gateway's requests on a tunnel that it took.
func (n *Node) serveTunnel(c net.Conn, h http.Handler) {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	n.leaving.mu.Lock()
	if n.leaving.tunnels == nil {
		n.leaving.tunnels = map[*http.Server]net.Conn{}
	}
	n.leaving.tunnels[srv] = c
	n.leaving.mu.Unlock()
	defer func() {
		n.leaving.mu.Lock()
		delete(n.leaving.tunnels, srv)
		n.leaving.mu.Unlock()
	}()
	serveConn(c, srv)
}

// Tunnels is how many tunnels to a gateway there are, with those that no request
// uses.
func (n *Node) Tunnels() int {
	n.leaving.mu.Lock()
	count := len(n.leaving.tunnels)
	n.leaving.mu.Unlock()
	if u := n.unused.Load(); u != nil {
		u.mu.Lock()
		count += u.parked
		u.mu.Unlock()
	}
	return count
}

// CloseTunnels ends the tunnels in use, each once its last answer is out, or
// when ctx ends.
func (n *Node) CloseTunnels(ctx context.Context) {
	n.leaving.mu.Lock()
	tunnels := make(map[*http.Server]net.Conn, len(n.leaving.tunnels))
	for srv, c := range n.leaving.tunnels {
		tunnels[srv] = c
	}
	n.leaving.mu.Unlock()
	var wg sync.WaitGroup
	for srv, c := range tunnels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.Shutdown(ctx)
			c.Close()
		}()
	}
	wg.Wait()
}

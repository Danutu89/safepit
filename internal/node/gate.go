package node

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// While a node hands its sandboxes over to the process that takes its place
// (handover.go), requests wait at the gate: first those that make, end or copy a
// sandbox, and during the switch all of them. None is refused. Afterwards they
// go to the new process, or on here if it did not take over.

type gatePhase int

const (
	gateOpen gatePhase = iota
	gateSettling
	gateHeld
	gateMoved // for good
)

type gate struct {
	mu      sync.Mutex
	phase   gatePhase
	changed chan struct{} // closed when phase changes; nil while nobody waits
	busy    int           // lifecycle requests under way
	idle    chan struct{} // closed when busy is 0 again; nil while nobody waits
	next    http.Handler  // of the process that took over
}

func (g *gate) set(p gatePhase) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.setLocked(p)
}

func (g *gate) setLocked(p gatePhase) {
	g.phase = p
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (g *gate) is(p gatePhase) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.phase == p
}

// waitChange returns when the phase is no longer p. Caller holds g.mu, which
// is released meanwhile.
func (g *gate) waitChange(ctx context.Context) error {
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	changed := g.changed
	g.mu.Unlock()
	defer g.mu.Lock()
	select {
	case <-changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// enter waits until the request may go on. leave ends it; next is where it goes
// instead when another process has the sandboxes.
func (g *gate) enter(ctx context.Context, lifecycle bool) (leave func(), next http.Handler, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		switch {
		case g.phase == gateMoved:
			return nil, g.next, nil
		case g.phase == gateHeld, g.phase == gateSettling && lifecycle:
			if err := g.waitChange(ctx); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !lifecycle {
			return func() {}, nil, nil
		}
		g.busy++
		return sync.OnceFunc(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.busy--; g.busy == 0 && g.idle != nil {
				close(g.idle)
				g.idle = nil
			}
		}), nil, nil
	}
}

// waitWhile returns once the phase isn't p.
func (g *gate) waitWhile(ctx context.Context, p gatePhase) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.phase == p {
		if err := g.waitChange(ctx); err != nil {
			return err
		}
	}
	return nil
}

// quiet waits until no lifecycle request is under way.
func (g *gate) quiet(ctx context.Context) error {
	for {
		g.mu.Lock()
		if g.busy == 0 {
			g.mu.Unlock()
			return nil
		}
		if g.idle == nil {
			g.idle = make(chan struct{})
		}
		idle := g.idle
		g.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// move sends everything to next from now on.
func (g *gate) move(next http.Handler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next = next
	g.setLocked(gateMoved)
}

// errMoved is for an operation that got past the gate, and found the sandbox
// with another process. Nothing of its request was used: reply sends it there.
const errMoved = publicError("the sandbox is with another process of the node")

// gated is what the node serves, through the gate.
func (n *Node) gated(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leave, next, err := n.gate.enter(r.Context(), isLifecycle(r))
		if err != nil {
			return // the client is gone
		}
		if next != nil {
			next.ServeHTTP(w, handover.Vouch(r))
			return
		}
		defer leave()
		h.ServeHTTP(w, r)
	})
}

// isLifecycle reports whether r changes which sandboxes there are, or what one
// is. An import may take an hour, and touches none: the process that began it
// ends it (WaitClosed).
func isLifecycle(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return false
	}
	path := r.URL.Path
	if strings.HasPrefix(path, "/internal/v1/snapshots/") && strings.HasSuffix(path, "/import") {
		return false
	}
	rest, ok := strings.CutPrefix(path, "/internal/v1/sandboxes/")
	if !ok {
		return true
	}
	_, what, _ := strings.Cut(rest, "/")
	return !strings.HasPrefix(what, "guest/") && !strings.HasPrefix(what, "preview/")
}

// wakeable is lock for a request that may wake the sandbox. While the node
// settles it waits with that, and without the lock.
func (n *Node) wakeable(ctx context.Context, id string) (*entry, error) {
	for {
		e, err := n.lock(id)
		if err != nil {
			return nil, err
		}
		if e.state.get() != proto.StateHibernated || !n.gate.is(gateSettling) {
			return e, nil
		}
		e.op.Unlock()
		if err := n.gate.waitWhile(ctx, gateSettling); err != nil {
			return nil, err
		}
	}
}

// successor returns the runtime as one that can be handed over.
func (n *Node) successor() (runtime.Successor, bool) {
	s, ok := n.cfg.Runtime.(runtime.Successor)
	return s, ok
}

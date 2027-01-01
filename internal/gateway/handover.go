package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	takeover "github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// A gateway without --ha that is replaced gives its place to a new process, which
// gets its ports and what is only in memory: the nodes. The old one ends what it
// has under way, and reaches the nodes through the new one meanwhile. With --ha
// the new process is another replica, and the old one drains (draining.go).

// NodeLink is what a gateway knows of a node only in its memory.
type NodeLink struct {
	ID       string   `json:"id"`
	Token    string   `json:"token"`
	URL      string   `json:"url,omitempty"` // "" for one with tunnels
	Features []string `json:"features,omitempty"`
	Pending  string   `json:"pending,omitempty"` // the token that it gets next
}

// GiveNodes lists the nodes for the process that takes over. From then on what
// the nodes ask for waits, for Moved or KeepNodes: it could change their tokens.
func (s *Server) GiveNodes(ctx context.Context) ([]NodeLink, error) {
	if s.ha {
		return nil, nil // the rows in the store have it all
	}
	for !s.nodeCalls.TryLock() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("a node is still registering: %w", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	s.nodesGiven = true
	var out []NodeLink
	for _, nc := range s.nodes.all() {
		if nc.isClosed() {
			continue
		}
		n := NodeLink{ID: nc.id, Token: nc.getToken(), URL: nc.directURL, Pending: s.pendingPlainOf(nc.id)}
		if nc.keepsActor.Load() {
			n.Features = append(n.Features, proto.NodeFeatureStates)
		}
		if nc.keepsBy.Load() {
			n.Features = append(n.Features, proto.NodeFeatureAttribution)
		}
		out = append(out, n)
	}
	return out, nil
}

// KeepNodes takes GiveNodes back.
func (s *Server) KeepNodes() {
	if s.nodesGiven {
		s.nodesGiven = false
		s.nodeCalls.Unlock()
	}
}

// nodeCall serves what a node asks for, here or, once this process is replaced,
// in the next one.
func (s *Server) nodeCall(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.ha || !strings.HasPrefix(r.URL.Path, "/internal/v1/nodes/") {
			h.ServeHTTP(w, r)
			return
		}
		s.nodeCalls.RLock()
		if f := s.moved.Load(); f != nil {
			s.nodeCalls.RUnlock()
			if strings.HasSuffix(r.URL.Path, "/tunnel") {
				s.writeErr(w, r, errStopping) // see NoTunnels
				return
			}
			f.Door(PublicDoor).ServeHTTP(w, r)
			return
		}
		defer s.nodeCalls.RUnlock()
		h.ServeHTTP(w, r)
	})
}

// NoTunnels refuses the tunnels of nodes once this process is replaced: they
// would lead to the next one through this one for as long as the node lives. The
// node dials again, and gets there by itself.
func (s *Server) NoTunnels(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.replaced.Load() && strings.HasPrefix(r.URL.Path, "/internal/v1/nodes/") && strings.HasSuffix(r.URL.Path, "/tunnel") {
			w.Header().Set("Connection", "close")
			s.writeErr(w, r, errStopping)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// PublicDoor is the door to Handler.
const PublicDoor = "public"

func (s *Server) pendingPlainOf(id string) string {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return s.pendingPlain[id].token
}

// TakeNodes makes the nodes of the process before this one known here, so that
// a request for one waits for its tunnels instead of failing.
func (s *Server) TakeNodes(nodes []NodeLink) {
	for _, n := range nodes {
		nc := s.newNodeConn(n.ID, n.Token, n.URL)
		nc.learn(n.Features)
		s.nodes.getOrPut(nc)
		if n.Pending != "" {
			s.rememberPendingPlain(n.ID, n.Pending)
		}
	}
}

// Moved says that another process has the place of this one, and how to reach
// it. What is under way here goes on; what the gateway does by itself ends.
func (s *Server) Moved(f *takeover.Forward) {
	s.replaced.Store(true)
	if s.ha {
		return // see app.Retire
	}
	s.moved.Store(f)
	close(s.movedOn)
	s.loopCancel()
	for _, nc := range s.nodes.all() {
		if nc.pool != nil {
			nc.close() // the parked tunnels: the node opens others, to the new process
		}
	}
	s.KeepNodes() // what waited goes on to that one
}

// NodesDoor is the door (package handover) through which the process before this
// one reaches the nodes: only this one has their tunnels and their tokens.
const NodesDoor = "nodes"

// NodesHandler serves NodesDoor.
func (s *Server) NodesHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, path, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if !ok {
			s.writeErr(w, r, &apiError{code: http.StatusNotFound, msg: "not found"})
			return
		}
		s.relayTo(w, r, id, "/"+path)
	})
}

// throughNext sends a request for a node through the process that took over.
func throughNext(f *takeover.Forward, nodeID string, req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Path, out.URL.RawPath = "/"+nodeID+req.URL.Path, ""
	return f.RoundTrip(NodesDoor, out)
}

// replacement is the connection that the node of nc has now, when nc was closed
// because the node registered again.
func (s *Server) replacement(nc *nodeConn) *nodeConn {
	if now, ok := s.nodes.get(nc.id); ok && now != nc && nc.isClosed() {
		return now
	}
	return nil
}

// nodeTransport is the way of a nodeConn to its node. What was not sent yet when
// that way is gone takes another: the node registered again, or this process was
// replaced. So does what the node did not take because the sandbox is moving,
// or because it has no room to wake there.
type nodeTransport struct {
	*http.Transport
	s  *Server
	nc *nodeConn
}

func (t *nodeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req, span := traceNode(req, t.nc.id)
	resp, err := t.roundTrip(req)
	telemetry.EndRequest(span, resp, err)
	return resp, err
}

func (t *nodeTransport) roundTrip(req *http.Request) (*http.Response, error) {
	if f := t.s.moved.Load(); f != nil {
		return throughNext(f, t.nc.id, req)
	}
	first, body := req, (*replayBody)(nil)
	if req.Body != nil && req.Body != http.NoBody {
		body = newReplayBody(req.Body)
		c := *req
		c.Body = body
		first = &c
	}
	resp, err := t.Transport.RoundTrip(first)
	if err == nil && movedAway(req, resp) && req.Context().Value(followed{}) == nil {
		return t.s.follow(req, body, resp)
	}
	if err == nil && noRoomToWake(req, resp) && req.Context().Value(followed{}) == nil {
		return t.s.wakeElsewhere(req, body, resp)
	}
	if err == nil || !errors.Is(err, errNoTunnel) {
		body.release()
		return resp, err
	}
	again := req
	if body != nil {
		b := body.again()
		if b == nil {
			return nil, err
		}
		c := *req
		c.Body = b
		again = &c
	}
	if f := t.s.moved.Load(); f != nil {
		return throughNext(f, t.nc.id, again)
	}
	if now := t.s.replacement(t.nc); now != nil {
		again = again.Clone(req.Context())
		again.Header.Set(proto.HeaderNodeToken, now.getToken())
		return now.client.Transport.RoundTrip(again)
	}
	if t.s.isLeaving() {
		if nc := t.s.awaitRelay(req.Context(), t.nc.id); nc != nil {
			return nc.client.Transport.RoundTrip(again)
		}
	}
	if again.Body != nil {
		again.Body.Close()
	}
	return nil, err
}

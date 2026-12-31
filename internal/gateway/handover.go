package gateway

import (
	"errors"
	"net/http"
	"strings"

	takeover "github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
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

// GiveNodes lists the nodes for the process that takes over.
func (s *Server) GiveNodes() []NodeLink {
	if s.ha {
		return nil // the rows in the store have it all
	}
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
	return out
}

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
// replaced.
type nodeTransport struct {
	*http.Transport
	s  *Server
	nc *nodeConn
}

func (t *nodeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if f := t.s.moved.Load(); f != nil {
		return throughNext(f, t.nc.id, req)
	}
	first, body := req, (*keptBody)(nil)
	if req.Body != nil && req.Body != http.NoBody {
		body = &keptBody{ReadCloser: req.Body, kept: true}
		c := *req
		c.Body = body
		first = &c
	}
	resp, err := t.Transport.RoundTrip(first)
	if err == nil || !errors.Is(err, errNoTunnel) {
		body.release()
		return resp, err
	}
	if f := t.s.moved.Load(); f != nil {
		return throughNext(f, t.nc.id, req)
	}
	if now := t.s.replacement(t.nc); now != nil {
		again := req.Clone(req.Context())
		again.Header.Set(proto.HeaderNodeToken, now.getToken())
		return now.client.Transport.RoundTrip(again)
	}
	if t.s.isLeaving() {
		if nc := t.s.awaitRelay(req.Context(), t.nc.id); nc != nil {
			return nc.client.Transport.RoundTrip(req)
		}
	}
	body.release()
	return nil, err
}

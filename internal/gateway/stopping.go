package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
)

// A server that is also the node of its sandboxes stops in two steps (app.Shutdown):
// first it takes nothing new and lets what is under way end, then the node goes.

var errStopping = &apiError{code: http.StatusServiceUnavailable, retryAfter: 1, msg: "the server is stopping and takes nothing new: try again"}

// underWay counts the requests that a stop waits for.
type underWay struct {
	mu       sync.Mutex
	n        int
	stopping bool
	none     chan struct{} // closed once it is stopping and n is 0
}

// begin lets a request in, until done; false when the server is stopping.
func (u *underWay) begin(waitedFor bool) (done func(), ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopping {
		return nil, false
	}
	if !waitedFor {
		return func() {}, true
	}
	u.n++
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.n--; u.n == 0 && u.stopping {
			close(u.none)
		}
	}, true
}

// admit is begin for a request of a client; it answers one that it refuses. A
// stop waits for the requests that do something: commands above all, and calls
// of MCP tools, creates, files being written. It does not wait for what may
// stay open for as long as the client likes: previews, and with GET terminals,
// tunnels, logs that are followed and events. Nor for downloads.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, preview bool) (done func(), ok bool) {
	if !preview && strings.HasPrefix(r.URL.Path, "/internal/") {
		return func() {}, true // of a node: what is under way needs it
	}
	done, ok = s.underWay.begin(!preview && r.Method != http.MethodGet && r.Method != http.MethodHead)
	if !ok {
		s.writeErr(w, r, errStopping)
	}
	return done, ok
}

// UnderWay is how many requests a stop would wait for now.
func (s *Server) UnderWay() int {
	s.underWay.mu.Lock()
	defer s.underWay.mu.Unlock()
	return s.underWay.n
}

// Drain has the gateway refuse every new request and start nothing by itself
// any more, and returns when what was under way has ended or ctx is done. Only
// Close comes after it.
func (s *Server) Drain(ctx context.Context) {
	u := &s.underWay
	u.mu.Lock()
	if !u.stopping {
		u.stopping, u.none = true, make(chan struct{})
		if u.n == 0 {
			close(u.none)
		}
	}
	none := u.none
	u.mu.Unlock()
	s.loopCancel()
	select {
	case <-none:
	case <-ctx.Done():
	}
}

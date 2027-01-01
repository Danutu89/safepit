package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// A wake ahead resumes a sandbox before its first call, so that the wait hides
// behind what comes before the call: the model writing it, a client
// connecting. Nobody waits for it. The node decides what to wake and keeps it
// from counting as activity (node.WakeAhead).

// wakeTimeout bounds a wake that nobody waits for, a restore from disk
// included.
const wakeTimeout = 2 * time.Minute

// handleWake is POST /v1/sandboxes/{id}/wake. It takes what an exec takes, and
// answers before the sandbox is awake.
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if err := s.awake(r.Context(), callerOf(r).own, nc, sb); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.wakeAhead(telemetry.SpanFrom(r.Context()), sb, nc, true)
	w.WriteHeader(http.StatusAccepted)
}

// wakeAhead asks the node of sb to wake it, without waiting. asked is a client
// that said so; without it the node wakes only what it paused by itself. The
// client may go: the wake ends on its own, or fails and changes nothing. Its
// spans go into the trace of parent, the request that asked, if there is one.
func (s *Server) wakeAhead(parent *telemetry.Span, sb store.Sandbox, nc *nodeConn, asked bool) {
	key := sb.NodeID + "/" + sb.ID
	path := "/internal/v1/sandboxes/" + sb.ID + "/wake-ahead"
	if asked {
		key += "?asked"
		path += "?asked=1"
	}
	if _, busy := s.waking.LoadOrStore(key, struct{}{}); busy {
		return
	}
	go func() {
		defer s.waking.Delete(key)
		ctx, cancel := context.WithTimeout(telemetry.ContextWith(s.baseCtx, parent), wakeTimeout)
		defer cancel()
		// A node older than this gateway doesn't know it (404): the first call
		// wakes the sandbox as before.
		if err := nc.do(ctx, http.MethodPost, path, nil, nil); err != nil && ctx.Err() == nil {
			s.log.InfoContext(ctx, "wake ahead failed", "sandbox", sb.ID, "node", nc.id, "err", err)
		}
	}()
}

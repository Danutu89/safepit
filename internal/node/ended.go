package node

import (
	"errors"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// The node remembers why a sandbox ended by itself for as long as the gateway
// keeps its record, so that a call about it gets that answer and not "not
// found". Only the newest maxEnded: whoever creates sandboxes can end them.
const (
	endedRetention = 24 * time.Hour
	maxEnded       = 1000
)

// exitWait is how long a request that lost its guest waits to learn whether
// the sandbox ended: the kernel closes the guest's connections first.
const exitWait = 500 * time.Millisecond

type endedSandbox struct {
	reason string
	at     time.Time
}

// goneError answers every call to a sandbox that ended by itself.
type goneError struct{ id, reason string }

func (e *goneError) Error() string { return "sandbox " + e.id + " was lost: " + e.reason }

// gone returns the error for a sandbox that ended by itself, or nil.
func (n *Node) gone(id string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if s, ok := n.ended[id]; ok {
		return &goneError{id, s.reason}
	}
	return nil
}

// checkEnded returns the error for e if its sandbox ended by itself. From the
// first time on the node no longer reports it as held; the reaper destroys
// what is left of it. Caller holds e.op.
func (n *Node) checkEnded(e *entry) error {
	switch e.state.get() {
	case proto.StateRunning:
	case proto.StatePaused:
		if e.manifest != nil {
			return nil // the snapshot has everything, see ensureRunning
		}
	default:
		return nil
	}
	if err := n.gone(e.id); err != nil {
		return err
	}
	reason, ended := n.exited(e.vm())
	if !ended {
		return nil
	}
	n.mu.Lock()
	n.rememberEnded(e.id, reason, time.Now())
	n.mu.Unlock()
	n.cfg.Metrics.Lost(reason)
	e.meter.moved(e, proto.StateDestroyed)
	args := []any{"sandbox", e.id, "reason", reason}
	if d, ok := n.cfg.Runtime.(runtime.ExitDetailer); ok {
		if how := d.ExitDetails(e.vm()); how != "" {
			args = append(args, "details", how)
		}
	}
	n.log.Warn("sandbox ended by itself", args...)
	select {
	case n.endedNow <- struct{}{}:
	default: // the heartbeat to come tells about this one too
	}
	return &goneError{e.id, reason}
}

func (n *Node) exited(vm string) (string, bool) {
	if c, ok := n.cfg.Runtime.(runtime.ExitChecker); ok {
		return c.Exited(vm)
	}
	return "", false
}

// EndedSince says which sandboxes ended by themselves since t, and why.
func (n *Node) EndedSince(t time.Time) map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]string{}
	for id, s := range n.ended {
		if !s.at.Before(t) {
			out[id] = s.reason
		}
	}
	return out
}

// rememberEnded makes room for one more first. Caller holds n.mu.
func (n *Node) rememberEnded(id, reason string, now time.Time) {
	var oldest string
	for k, s := range n.ended {
		if n.sbx[k] != nil {
			continue // not destroyed yet: it must stay known as ended
		}
		if now.Sub(s.at) > endedRetention {
			delete(n.ended, k)
		} else if oldest == "" || s.at.Before(n.ended[oldest].at) {
			oldest = k
		}
	}
	if len(n.ended) >= maxEnded {
		delete(n.ended, oldest)
	}
	n.ended[id] = endedSandbox{reason: reason, at: now}
}

// unreachable answers a request whose guest could not be reached or went away
// before it answered. done gives up the request's hold on the sandbox.
func (n *Node) unreachable(w http.ResponseWriter, r *http.Request, id string, done func(), err error) {
	done()
	if gone := n.awaitEnd(r, id); gone != nil {
		n.reply(w, r, nil, gone)
		return
	}
	writeErr(w, http.StatusBadGateway, n.internalError(r, "sandbox unreachable", err))
}

// noticeEnd, deferred, looks at the sandbox whose answer broke off half way:
// too late to tell this caller, but the state is right at once.
func (n *Node) noticeEnd(r *http.Request, id string, done func()) {
	if p := recover(); p != nil {
		done()
		_ = n.awaitEnd(r, id)
		panic(p)
	}
}

// awaitEnd waits up to exitWait for the sandbox to turn out to have ended.
func (n *Node) awaitEnd(r *http.Request, id string) error {
	for deadline := time.Now().Add(exitWait); ; {
		if err := n.gone(id); err != nil {
			return err
		}
		if e, ok := n.get(id); ok {
			if _, ended := n.exited(e.vm()); ended {
				break
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-time.After(10 * time.Millisecond):
		}
	}
	e, err := n.lock(id)
	if err == nil {
		e.op.Unlock() // it runs again, or its snapshot can bring it back
		return nil
	}
	var gone *goneError
	if errors.As(err, &gone) {
		return gone
	}
	return nil
}

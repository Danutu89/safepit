package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// A lease says that somebody works with a sandbox although nothing in it shows
// it: an agent that waits for its model, or for a person. While one has not
// expired the sandbox is not paused for being idle, nor deleted for it. A pause
// that a client asks for still happens.

// maxLeases bounds the leases of one sandbox that have not expired.
const maxLeases = 64

// leases are those of one sandbox, by ID, with their end. Guarded by entry.op.
type leases struct {
	until map[string]time.Time
}

// active drops the leases that ended and reports whether one is left. Being
// idle counts from the end of the last one.
func (l *leases) active(e *entry, now time.Time) bool {
	for id, end := range l.until {
		if now.Before(end) {
			continue
		}
		delete(l.until, id)
		if at := end.UnixNano(); at > e.busyAt.Load() {
			e.busyAt.Store(at)
		}
	}
	return len(l.until) > 0
}

func (l *leases) restore(until map[string]time.Time) { l.until = maps.Clone(until) }

// leaseError is a lease request that makes no sense.
type leaseError struct{ error }

var errTooManyLeases = fmt.Errorf("the sandbox has %d leases already: delete one, or renew it under the same id", maxLeases)

// PutLease makes or renews a lease. It is a call like any other: it wakes a
// sandbox that was paused for being idle, so that one with a lease runs.
func (n *Node) PutLease(ctx context.Context, id, lease string, ttlSec int) (*proto.Lease, error) {
	if err := proto.CheckLease(lease, ttlSec); err != nil {
		return nil, leaseError{err}
	}
	e, err := n.acquireLocked(ctx, id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	now := time.Now()
	e.leases.active(e, now)
	if _, renewed := e.leases.until[lease]; !renewed && len(e.leases.until) >= maxLeases {
		return nil, errTooManyLeases
	}
	if e.leases.until == nil {
		e.leases.until = map[string]time.Time{}
	}
	end := now.Add(time.Duration(ttlSec) * time.Second).UTC().Round(0)
	e.leases.until[lease] = end
	n.keep(e)
	return &proto.Lease{ID: lease, SandboxID: id, TTLSec: ttlSec, ExpiresAt: end}, nil
}

// DeleteLease ends a lease, if it is still there. It wakes nothing. Being idle
// counts from now on.
func (n *Node) DeleteLease(id, lease string) error {
	e, err := n.lock(id)
	if err != nil {
		return err
	}
	defer e.op.Unlock()
	now := time.Now()
	e.leases.active(e, now)
	if _, ok := e.leases.until[lease]; !ok {
		return nil
	}
	delete(e.leases.until, lease)
	e.busyAt.Store(now.UnixNano())
	n.keep(e)
	return nil
}

func (n *Node) handlePutLease(w http.ResponseWriter, r *http.Request) {
	var req proto.LeaseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	l, err := n.PutLease(r.Context(), r.PathValue("id"), r.PathValue("lease"), req.TTLSec)
	var bad leaseError
	switch {
	case errors.As(err, &bad):
		writeErr(w, http.StatusBadRequest, bad)
	case errors.Is(err, errTooManyLeases):
		writeErr(w, http.StatusConflict, err)
	default:
		n.reply(w, r, l, err)
	}
}

func (n *Node) handleDeleteLease(w http.ResponseWriter, r *http.Request) {
	if err := n.DeleteLease(r.PathValue("id"), r.PathValue("lease")); err != nil {
		n.reply(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

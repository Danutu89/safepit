package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// An agent whose sandbox was refused a host can see which ones, and ask for
// access; only a human approves. Approving goes through changeEgress, as
// PATCH /v1/sandboxes/{id}/egress does: it gives the key that approves no more
// than that would. No MCP tool approves, and no token bound to a sandbox.

const (
	// maxAccessHosts bounds the hosts of one request.
	maxAccessHosts = 10
	// maxAccessReason bounds its reason, in bytes.
	maxAccessReason = 500
	// maxPendingAccess bounds the pending requests of one sandbox.
	maxPendingAccess = 5
)

// ---- what was blocked ----

// handleEgressBlocked is GET /v1/sandboxes/{id}/egress/blocked. Like the exec
// history it is on the node, and asking for it wakes nothing.
func (s *Server) handleEgressBlocked(w http.ResponseWriter, r *http.Request) {
	q := ""
	if v := r.URL.Query().Get("within_ms"); v != "" {
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ms < 0 {
			s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "within_ms must be a number of milliseconds, 0 or more"})
			return
		}
		q = "?within_ms=" + strconv.FormatInt(ms, 10)
	}
	sb, nc, err := s.loadSandbox(r)
	list := []proto.BlockedHost{}
	if err == nil {
		err = s.blockedOn(r.Context(), sb, nc, q, &list)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) blockedOn(ctx context.Context, sb store.Sandbox, nc *nodeConn, query string, out *[]proto.BlockedHost) error {
	return olderNode(nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes/"+sb.ID+"/egress/blocked"+query, nil, out), nc, "list blocked hosts")
}

// ---- access requests ----

func accessInfo(ar store.AccessRequest) proto.AccessRequest {
	return proto.AccessRequest{ID: ar.ID, SandboxID: ar.SandboxID, Hosts: ar.Hosts, Reason: ar.Reason, State: ar.State,
		CreatedAt: ar.CreatedAt, DecidedAt: ar.DecidedAt}
}

// accessHosts checks the hosts of a request and returns them canonical, sorted
// and without repeats.
func accessHosts(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, &apiError{code: http.StatusBadRequest, msg: "hosts: name at least one host"}
	}
	if len(in) > maxAccessHosts {
		return nil, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("hosts: at most %d in one request", maxAccessHosts)}
	}
	out := make([]string, 0, len(in))
	for _, h := range in {
		name, err := egress.CheckAccessHost(h)
		if err != nil {
			return nil, &apiError{code: http.StatusBadRequest, msg: "hosts: " + err.Error()}
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func accessReason(reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if len(reason) > maxAccessReason {
		return "", &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("reason: at most %d bytes", maxAccessReason)}
	}
	if !storableText(reason) {
		return "", &apiError{code: http.StatusBadRequest, msg: "reason: not valid text"}
	}
	return reason, nil
}

// errAlreadyAllowed is the answer to a request for hosts the sandbox reaches.
func errAlreadyAllowed(hosts []string) error {
	return &apiError{code: http.StatusConflict, kind: "already_allowed", msg: "already allowed for this sandbox: " + strings.Join(hosts, ", ") +
		"; if a connection to it was refused, the reason is another one (X-Safepit-Egress-Reason says which, e.g. a private address)"}
}

// askAccess makes a request of sb for c, or returns the pending one for the
// same hosts. Hosts the sandbox already reaches are left out of it.
func (s *Server) askAccess(ctx context.Context, c caller, sb store.Sandbox, req proto.CreateAccessRequest) (store.AccessRequest, bool, error) {
	hosts, err := accessHosts(req.Hosts)
	if err != nil {
		return store.AccessRequest{}, false, err
	}
	reason, err := accessReason(req.Reason)
	if err != nil {
		return store.AccessRequest{}, false, err
	}
	if p := s.sealedPolicy(sb); p != nil {
		missing := slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return egress.Covered(p.AllowDomains, h) })
		if len(missing) == 0 {
			return store.AccessRequest{}, false, errAlreadyAllowed(hosts)
		}
		hosts = missing
	}
	ar := store.AccessRequest{
		ID: newID("ar"), OwnerID: c.owner, SandboxID: sb.ID, Hosts: hosts, Reason: reason, State: proto.AccessPending, CreatedAt: time.Now().UTC(),
	}
	ar, made, err := s.cfg.Store.CreateAccessRequest(ctx, ar, maxPendingAccess, aboutAccess(newEvent(ctx, proto.EventAccessCreated, ""), ar))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return store.AccessRequest{}, false, &apiError{code: http.StatusNotFound, msg: "sandbox not found"}
	case errors.Is(err, store.ErrTooManyAccessRequests):
		return store.AccessRequest{}, false, &apiError{code: http.StatusConflict, kind: "too_many_access_requests",
			msg: fmt.Sprintf("this sandbox has %d access requests waiting for a human; wait for them to be decided", maxPendingAccess)}
	case err != nil:
		return store.AccessRequest{}, false, s.storeErr(err)
	}
	return ar, made, nil
}

// handleCreateAccessRequest is POST /v1/sandboxes/{id}/access-requests: 201
// with a new request, 200 with the pending one for the same hosts.
func (s *Server) handleCreateAccessRequest(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	sb, err := s.ownSandbox(r.Context(), c, r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	var req proto.CreateAccessRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	ar, made, err := s.askAccess(r.Context(), c, sb, req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	code := http.StatusOK
	if made {
		code = http.StatusCreated
	}
	writeJSON(w, code, accessInfo(ar))
}

// handleListAccessRequests is GET /v1/access-requests?state=&sandbox=: those
// of the sandboxes the caller may use, the oldest first.
func (s *Server) handleListAccessRequests(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	q := store.AccessRequestQuery{OwnerID: c.owner, SandboxID: r.URL.Query().Get("sandbox"), State: r.URL.Query().Get("state")}
	switch q.State {
	case "", proto.AccessPending, proto.AccessApproved, proto.AccessDenied:
	default:
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "state must be pending, approved or denied"})
		return
	}
	if !storableText(q.SandboxID) {
		writeJSON(w, http.StatusOK, []proto.AccessRequest{})
		return
	}
	list, err := s.cfg.Store.ListAccessRequests(r.Context(), q)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	out := []proto.AccessRequest{}
	seen := map[string]bool{} // whether c may use the sandbox
	for _, ar := range list {
		may, ok := seen[ar.SandboxID]
		if !ok {
			may = c.policy == nil && c.sandboxID == ""
			if !may {
				_, err := s.ownSandbox(r.Context(), c, ar.SandboxID)
				var ae *apiError
				if err != nil && !(errors.As(err, &ae) && ae.code == http.StatusNotFound) {
					s.writeErr(w, r, err)
					return
				}
				may = err == nil
			}
			seen[ar.SandboxID] = may
		}
		if may {
			out = append(out, accessInfo(ar))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// accessOf finds request id if c may decide it: one of a sandbox c may use.
func (s *Server) accessOf(ctx context.Context, c caller, id string) (store.AccessRequest, error) {
	notFound := &apiError{code: http.StatusNotFound, msg: "access request not found"}
	if !storableText(id) {
		return store.AccessRequest{}, notFound
	}
	ar, err := s.cfg.Store.GetAccessRequest(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && ar.OwnerID != c.owner {
		return store.AccessRequest{}, notFound
	}
	if err != nil {
		return store.AccessRequest{}, s.storeErr(err)
	}
	if _, err := s.ownSandbox(ctx, c, ar.SandboxID); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.code == http.StatusNotFound {
			return store.AccessRequest{}, notFound
		}
		return store.AccessRequest{}, err // the store: the request may well exist
	}
	return ar, nil
}

// handleDecideAccess is POST /v1/access-requests/{id}/approve and /deny.
func (s *Server) handleDecideAccess(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ar, err := s.decideAccess(r.Context(), callerOf(r), r.PathValue("id"), approve)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, accessInfo(ar))
	}
}

// decideAccess approves or denies a pending request. It holds the lock of the
// sandbox's egress throughout: a second decision, and any other change of the
// policy, waits for it, and then finds the request decided.
func (s *Server) decideAccess(ctx context.Context, c caller, id string, approve bool) (store.AccessRequest, error) {
	if c.sandboxID != "" {
		return store.AccessRequest{}, &apiError{code: http.StatusForbidden, msg: "a token bound to a sandbox can't decide access requests"}
	}
	ar, err := s.accessOf(ctx, c, id)
	if err != nil {
		return ar, err
	}
	unlock, err := s.lockEgress(ctx, ar.SandboxID)
	if err != nil {
		return ar, err
	}
	defer unlock()
	if ar, err = s.accessOf(ctx, c, id); err != nil {
		return ar, err
	}
	if ar.State != proto.AccessPending {
		return ar, &apiError{code: http.StatusConflict, msg: "access request " + ar.ID + " is already " + ar.State}
	}
	state := proto.AccessDenied
	if approve {
		state = proto.AccessApproved
		_, err := s.changeEgressLocked(ctx, c, ar.SandboxID, func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error) {
			if cur == nil {
				return nil, errPolicyUnknown(http.StatusConflict)
			}
			next := *cur
			next.AllowDomains = slices.Clone(cur.AllowDomains)
			for _, h := range ar.Hosts {
				if !egress.Covered(next.AllowDomains, h) {
					next.AllowDomains = append(next.AllowDomains, h)
				}
			}
			return &next, nil
		})
		if err != nil {
			return ar, err
		}
	}
	now := time.Now().UTC()
	// Past this point the policy has changed: the client leaving doesn't undo
	// the record of it.
	decided := ar
	decided.State, decided.DecidedAt = state, &now
	if err := s.cfg.Store.DecideAccessRequest(context.WithoutCancel(ctx), ar.ID, state, now, aboutAccess(newEvent(ctx, proto.EventAccessDecided, ""), decided)); err != nil {
		if approve {
			s.log.ErrorContext(ctx, "access request approved, its hosts allowed, but not marked approved", "request", ar.ID, "sandbox", ar.SandboxID, "err", err)
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			return ar, &apiError{code: http.StatusNotFound, msg: "access request not found"}
		case errors.Is(err, store.ErrConflict):
			return ar, &apiError{code: http.StatusConflict, msg: "access request " + ar.ID + " was decided meanwhile"}
		}
		return ar, s.storeErr(err)
	}
	return decided, nil
}

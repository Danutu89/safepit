package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// EgressBlocked returns the hosts the egress policy of a sandbox refused, the
// latest first: those of the last within, or all its node keeps for 0.
func (c *Client) EgressBlocked(ctx context.Context, id string, within time.Duration) ([]proto.BlockedHost, error) {
	var q url.Values
	if within > 0 {
		q = url.Values{"within_ms": {strconv.FormatInt(within.Milliseconds(), 10)}}
	}
	list := []proto.BlockedHost{}
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/egress/blocked", q, nil, &list)
	return list, err
}

// RequestAccess asks a human to let a sandbox reach more hosts. A pending
// request for the same hosts is returned instead of a new one.
func (c *Client) RequestAccess(ctx context.Context, id string, req proto.CreateAccessRequest) (proto.AccessRequest, error) {
	var ar proto.AccessRequest
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/access-requests", nil, req, &ar)
	return ar, err
}

// ListAccessRequests returns the access requests of the sandboxes the key may
// use, the oldest first; state and sandbox narrow it when they are set.
func (c *Client) ListAccessRequests(ctx context.Context, state, sandbox string) ([]proto.AccessRequest, error) {
	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	if sandbox != "" {
		q.Set("sandbox", sandbox)
	}
	list := []proto.AccessRequest{}
	err := c.doJSON(ctx, http.MethodGet, "/v1/access-requests", q, nil, &list)
	return list, err
}

// ApproveAccess adds the hosts of a pending request to its sandbox's
// allowlist, with what the key may do to that policy and nothing more.
func (c *Client) ApproveAccess(ctx context.Context, id string) (proto.AccessRequest, error) {
	return c.decideAccess(ctx, id, "approve")
}

// DenyAccess refuses a pending request; the policy stays as it is.
func (c *Client) DenyAccess(ctx context.Context, id string) (proto.AccessRequest, error) {
	return c.decideAccess(ctx, id, "deny")
}

func (c *Client) decideAccess(ctx context.Context, id, op string) (proto.AccessRequest, error) {
	var ar proto.AccessRequest
	err := c.doJSON(ctx, http.MethodPost, "/v1/access-requests/"+url.PathEscape(id)+"/"+op, nil, nil, &ar)
	return ar, err
}

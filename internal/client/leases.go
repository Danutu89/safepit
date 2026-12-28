package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/Danutu89/safepit/internal/proto"
)

// Pause pauses a sandbox until Resume: no other call wakes it.
func (c *Client) Pause(ctx context.Context, id string) (proto.Sandbox, error) {
	return c.lifecycle(ctx, id, "pause")
}

// Resume makes a paused or hibernated sandbox run.
func (c *Client) Resume(ctx context.Context, id string) (proto.Sandbox, error) {
	return c.lifecycle(ctx, id, "resume")
}

func (c *Client) lifecycle(ctx context.Context, id, op string) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/"+op, nil, nil, &sb)
	return checkSandbox(sb, err)
}

// PutLease makes a lease, or renews it: until it ends the sandbox is not paused
// or deleted for being idle.
func (c *Client) PutLease(ctx context.Context, id, lease string, ttlSec int) (proto.Lease, error) {
	var l proto.Lease
	err := c.doJSON(ctx, http.MethodPut, sandboxPath(id)+"/leases/"+url.PathEscape(lease), nil, proto.LeaseRequest{TTLSec: ttlSec}, &l)
	return l, err
}

// DeleteLease ends a lease, if it is still there.
func (c *Client) DeleteLease(ctx context.Context, id, lease string) error {
	return c.doJSON(ctx, http.MethodDelete, sandboxPath(id)+"/leases/"+url.PathEscape(lease), nil, nil, nil)
}

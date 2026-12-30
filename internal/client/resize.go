package client

import (
	"context"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
)

// ResizeSandbox changes the size of a sandbox. With req.Restart it returns once
// that has begun; Sandbox.Rebuild of GetSandbox tells how it goes.
func (c *Client) ResizeSandbox(ctx context.Context, id string, req proto.ResizeRequest) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodPatch, sandboxPath(id), nil, req, &sb)
	return checkSandbox(sb, err)
}

// UpdateSandbox changes the name and the end of a sandbox.
func (c *Client) UpdateSandbox(ctx context.Context, id string, req proto.UpdateSandboxRequest) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodPatch, sandboxPath(id), nil, req, &sb)
	return checkSandbox(sb, err)
}

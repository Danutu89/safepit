package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/Danutu89/safepit/internal/proto"
)

// ExecHistory returns what ran in a sandbox through exec, the newest first. A
// sandbox that is paused stays paused.
func (c *Client) ExecHistory(ctx context.Context, id string) ([]proto.ExecRecord, error) {
	list := []proto.ExecRecord{}
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/history", nil, nil, &list)
	return list, err
}

// ExecOutput returns the end of what one command of the history printed.
func (c *Client) ExecOutput(ctx context.Context, id, exec string) (proto.ExecOutput, error) {
	var out proto.ExecOutput
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/history/"+url.PathEscape(exec)+"/output", nil, nil, &out)
	return out, err
}

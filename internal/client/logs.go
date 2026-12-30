package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
)

// Logs returns what the start hooks and background processes of a sandbox
// printed after a cursor, or the newest of it when after is "". "0" is from the
// oldest on, and a limit of 0 the server's default. A sandbox that is paused stays
// paused, and one that is gone has its logs for a while.
func (c *Client) Logs(ctx context.Context, id, after string, limit int) (proto.LogPage, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var page proto.LogPage
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/logs", q, nil, &page)
	return page, err
}

// DeleteLogs deletes the logs that are kept of a sandbox, which may be gone.
func (c *Client) DeleteLogs(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, sandboxPath(id)+"/logs", nil, nil, nil)
}

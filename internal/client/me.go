package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/Danutu89/safepit/internal/proto"
)

// ListTemplates lists what a sandbox can be made from. A server from before
// this route answers 404.
func (c *Client) ListTemplates(ctx context.Context) ([]proto.TemplateInfo, error) {
	var out []proto.TemplateInfo
	err := c.doJSON(ctx, http.MethodGet, "/v1/templates", nil, nil, &out)
	return out, err
}

// Me tells which API key the client uses, and what it may do. A server from
// before this route answers 404.
func (c *Client) Me(ctx context.Context) (proto.Me, error) {
	var out proto.Me
	err := c.doJSON(ctx, http.MethodGet, "/v1/me", nil, nil, &out)
	return out, err
}

// CreateMCPToken makes a token that opens only the MCP endpoint of one sandbox.
func (c *Client) CreateMCPToken(ctx context.Context, id string) (proto.MCPToken, error) {
	var out proto.MCPToken
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/mcp-token", nil, nil, &out)
	if err == nil && out.Token == "" {
		err = errors.New("the gateway's answer has no token")
	}
	return out, err
}

// CheckMCP reports whether the client's key opens the MCP endpoint of the
// sandbox id, or with "" the one of all sandboxes. It runs no tool.
func (c *Client) CheckMCP(ctx context.Context, id string) error {
	path := "/mcp"
	if id != "" {
		path += "/" + url.PathEscape(id)
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusMethodNotAllowed {
		return nil // the key was looked at first: only POST does something
	}
	if err == nil {
		err = errors.New("the server's answer is not that of an MCP endpoint")
	}
	return err
}

// Discover asks the server what it says without a key. It says nothing if it is
// older than that.
func (c *Client) Discover(ctx context.Context) (proto.Discovery, error) {
	var out proto.Discovery
	err := c.doJSON(ctx, http.MethodGet, "/.well-known/safepit", nil, nil, &out)
	if e := (*APIError)(nil); errors.As(err, &e) && e.StatusCode == http.StatusNotFound {
		return proto.Discovery{}, nil
	}
	return out, err
}

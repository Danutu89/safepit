package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/Danutu89/safepit/internal/proto"
)

func authProfilePath(agent string) string {
	return "/v1/auth-profiles/" + url.PathEscape(agent)
}

// ListAgentAccounts lists the agent accounts that the caller may use. A server
// from before them has none.
func (c *Client) ListAgentAccounts(ctx context.Context) ([]proto.AgentAccountInfo, error) {
	list := []proto.AgentAccountInfo{}
	err := c.doJSON(ctx, http.MethodGet, "/v1/agent-accounts", nil, nil, &list)
	if e := (*APIError)(nil); errors.As(err, &e) && e.StatusCode == http.StatusNotFound {
		err = nil
	}
	return list, err
}

// ListAuthProfiles lists the coding agents the caller is logged in to. No
// request gives a session back.
func (c *Client) ListAuthProfiles(ctx context.Context) ([]proto.AuthProfile, error) {
	var list []proto.AuthProfile
	err := c.doJSON(ctx, http.MethodGet, "/v1/auth-profiles", nil, nil, &list)
	if list == nil {
		list = []proto.AuthProfile{}
	}
	return list, err
}

// StartAgentLogin starts a sandbox to log in to agent in. CommitAgentLogin
// keeps the session made there; the caller deletes the sandbox.
func (c *Client) StartAgentLogin(ctx context.Context, agent string) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodPost, authProfilePath(agent)+"/login-sandbox", nil, nil, &sb)
	return checkSandbox(sb, err)
}

// CommitAgentLogin keeps the session that sandboxID has of agent.
func (c *Client) CommitAgentLogin(ctx context.Context, agent, sandboxID string) error {
	return c.doJSON(ctx, http.MethodPost, authProfilePath(agent)+"/commit", nil, proto.AuthCommitRequest{SandboxID: sandboxID}, nil)
}

// SetAgentToken keeps a token the agent's vendor made for use without a
// browser (claude setup-token).
func (c *Client) SetAgentToken(ctx context.Context, agent, token string) error {
	if err := checkText("the token", token); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPut, authProfilePath(agent), nil, proto.AuthTokenRequest{SetupToken: token}, nil)
}

// DeleteAgentLogin forgets the login to agent, here and in the sandboxes that
// have it. Without force it is refused while a sandbox holds an exclusive one.
func (c *Client) DeleteAgentLogin(ctx context.Context, agent string, force bool) (proto.AuthLogout, error) {
	var q url.Values
	if force {
		q = url.Values{"force": {"true"}}
	}
	var out proto.AuthLogout
	err := c.doJSON(ctx, http.MethodDelete, authProfilePath(agent), q, nil, &out)
	return out, err
}

package proto

import "time"

// AgentAccount is the login of an owner at the vendor of a coding agent, as the
// admin API shows it: without the token.
type AgentAccount struct {
	OwnerID    string     `json:"owner_id"`
	Agent      string     `json:"agent" enum:"agy,claude,codex,copilot,opencode-go"`
	Name       string     `json:"name"`
	Default    bool       `json:"default" doc:"Used when a request names only the agent"`
	Version    int64      `json:"version" doc:"Goes up with every write"`
	AccountID  string     `json:"account_id,omitempty"`
	Email      string     `json:"email,omitempty"`
	Plan       string     `json:"plan,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty" doc:"As written. The server does nothing about it"`
	Unreadable bool       `json:"unreadable,omitempty" doc:"It was stored with another cluster secret: write it again"`
	Rollout    *Rollout   `json:"rollout,omitempty" doc:"Only in the answers about one account, not in the list"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// PutAgentAccountRequest is the body of
// PUT /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}.
type PutAgentAccountRequest struct {
	Token     string     `json:"token" doc:"What the vendor accepts from its client: a setup token, an access token, or an API key. No answer ever has it"`
	AccountID string     `json:"account_id,omitempty" doc:"codex: the ChatGPT account, sent as ChatGPT-Account-ID. Needed there"`
	Email     string     `json:"email,omitempty" doc:"codex: what the client shows. The sandbox can read it"`
	Plan      string     `json:"plan,omitempty" doc:"codex: chatgpt_plan_type of the login, which decides what the client offers. The sandbox can read it"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Default   *bool      `json:"default,omitempty" doc:"true takes it from the other accounts of the agent. The first account has it anyway"`
	IfVersion *int64     `json:"if_version,omitempty" doc:"Write only over this version. 0: only if there is none"`
}

// UpdateAgentAccountRequest is the body of PATCH on the same path. What is left
// out stays.
type UpdateAgentAccountRequest struct {
	Token     *string    `json:"token,omitempty"`
	AccountID *string    `json:"account_id,omitempty"`
	Email     *string    `json:"email,omitempty"`
	Plan      *string    `json:"plan,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Default   *bool      `json:"default,omitempty" doc:"Only true"`
	IfVersion *int64     `json:"if_version,omitempty" doc:"Write only over this version"`
}

// AgentAccountInfo is an account as the owner's API keys see it
// (GET /v1/agent-accounts).
type AgentAccountInfo struct {
	Agent string `json:"agent"`
	Name  string `json:"name"`
	// Default: agent_auth can name only the agent.
	Default   bool       `json:"default"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// SandboxAccount is an account that a sandbox uses.
type SandboxAccount struct {
	Agent   string `json:"agent"`
	Account string `json:"account"`
}

// AgentAuthRequest is the body of PUT /v1/sandboxes/{id}/agent-auth.
type AgentAuthRequest struct {
	// AgentAuth are agents, each as agent=name or as agent alone for the default
	// account. An empty list removes them all.
	AgentAuth []string `json:"agent_auth"`
}

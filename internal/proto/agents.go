package proto

import "time"

// What makes the API easier for agents: what a key may do, which templates
// there are, which hosts were refused, and asking a human for access.

// TemplateInfo is one item of GET /v1/templates, which answers a list.
type TemplateInfo struct {
	ID          string `json:"id"`
	Description string `json:"description,omitempty"`
	VCPUs       int    `json:"vcpus"`
	MemoryMiB   int    `json:"memory_mib"`
	DiskMiB     int    `json:"disk_mib,omitempty"`
	// Default: a sandbox made without a template starts from this one.
	Default bool `json:"default,omitempty"`
	// Installed is false when no node has the files of the template, so that
	// no sandbox can be made from it. Nil when the nodes don't say.
	Installed *bool `json:"installed,omitempty"`
}

// Me is GET /v1/me: the key of the caller, and what it may do.
type Me struct {
	OwnerID string `json:"owner_id"`
	KeyID   string `json:"key_id"`
	KeyName string `json:"key_name,omitempty"`
	// Limits is nil for a key without a policy. Its egress has no credentials.
	Limits *KeyPolicy `json:"limits,omitempty"`
	// Sandboxes counts the live ones that the key sees.
	Sandboxes int      `json:"sandboxes"`
	Version   string   `json:"version"`
	Region    string   `json:"region,omitempty" doc:"The region of the server, when it has one"`
	Owner     *MeOwner `json:"owner,omitempty" doc:"What holds for all the keys of the owner"`
}

// BlockedHost is one item of GET /v1/sandboxes/{id}/egress/blocked, which
// answers a list, the latest first: a host that the egress policy refused. The
// node keeps the last MaxBlockedHosts of a sandbox, in memory only. With
// ?within_ms=N it answers only those refused in the last N milliseconds, by the
// clock of the node.
type BlockedHost struct {
	Host   string    `json:"host"`
	Port   int       `json:"port,omitempty"`
	Count  int       `json:"count"`
	LastAt time.Time `json:"last_at"`
}

// MaxBlockedHosts is how many BlockedHosts are kept for a sandbox.
const MaxBlockedHosts = 50

// The states of an AccessRequest.
const (
	AccessPending  = "pending"
	AccessApproved = "approved"
	AccessDenied   = "denied"
)

// AccessRequest is a sandbox's wish to reach more hosts. An agent makes it with
// POST /v1/sandboxes/{id}/access-requests or the MCP tool request_access. It
// changes nothing by itself: a human approves or denies it, with `sp access` or
// POST /v1/access-requests/{id}/{approve|deny}. No MCP tool can do that, nor a
// token bound to one sandbox.
type AccessRequest struct {
	ID        string     `json:"id"`
	SandboxID string     `json:"sandbox_id"`
	Hosts     []string   `json:"hosts"`
	Reason    string     `json:"reason,omitempty"` // the agent's words: not to be trusted
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// CreateAccessRequest is the body of POST /v1/sandboxes/{id}/access-requests.
type CreateAccessRequest struct {
	Hosts  []string `json:"hosts"`
	Reason string   `json:"reason,omitempty"`
}

package proto

import "time"

// The admin API, for whoever runs the server: docs/ADMIN-API.md. The tag doc is
// what its OpenAPI document says of a field, and enum are the values it has.

const (
	// HeaderOwner is the owner that a request with an admin token to /v1 or /mcp
	// acts for, and HeaderActor who is behind it, in words of the service that
	// sends it.
	HeaderOwner = "X-Safepit-Owner"
	HeaderActor = "X-Safepit-Actor"

	// MaxActor bounds HeaderActor.
	MaxActor = 128
)

// AdminInfo answers GET /admin/v1.
type AdminInfo struct {
	Version           string   `json:"version"`
	Features          []string `json:"features" doc:"What this server implements, by the names in docs/ADMIN-API.md"`
	EventRetentionSec int      `json:"event_retention_sec" doc:"How long events are kept"`
	UsageGraceSec     int      `json:"usage_grace_sec" doc:"How long after its end an hour of usage still changes"`
}

// AdminKey is an API key without the key itself.
type AdminKey struct {
	ID         string     `json:"id"`
	OwnerID    string     `json:"owner_id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix" doc:"The first 12 characters of the key"`
	Policy     *KeyPolicy `json:"policy,omitempty" doc:"Not there: the key may do all that its owner may, unless it is unreadable"`
	Unreadable bool       `json:"unreadable,omitempty" doc:"A newer version stored the policy: the key opens nothing until it gets another"`
	SandboxID  string     `json:"sandbox_id,omitempty" doc:"The only sandbox that a token made with POST /v1/sandboxes/{id}/mcp-token opens"`
	ParentID   string     `json:"parent_id,omitempty" doc:"The key that such a token was made with, or the admin token"`
	LastUsed   *KeyUse    `json:"last_used,omitempty" doc:"Not there: never, or not since the server counts it"`
	CreatedAt  time.Time  `json:"created_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// CreateKeyRequest is the body of POST /admin/v1/owners/{owner}/keys.
type CreateKeyRequest struct {
	Name   string     `json:"name,omitempty" doc:"At most 200 bytes. For people; it need not be unique"`
	Policy *KeyPolicy `json:"policy,omitempty" doc:"Left out: the key may do all that its owner may"`
}

// NewKey is the only answer with a key in it.
type NewKey struct {
	AdminKey
	Key string `json:"key" doc:"Shown only here"`
}

// UpdateKeyRequest is the body of PATCH /admin/v1/owners/{owner}/keys/{key}.
type UpdateKeyRequest struct {
	Name         *string    `json:"name,omitempty" doc:"At most 200 bytes"`
	Policy       *KeyPolicy `json:"policy,omitempty" doc:"Replaces all of it"`
	RemovePolicy bool       `json:"remove_policy,omitempty" doc:"The key may then do all that its owner may. Not together with policy"`
}

// SecretBinding is a place that a secret goes to.
type SecretBinding struct {
	Domain   string `json:"domain" doc:"Such as github.com or *.github.com"`
	Header   string `json:"header" doc:"Such as Authorization"`
	Format   string `json:"format,omitempty" doc:"raw (default), bearer, basic, or basic:USER"`
	OnlySent bool   `json:"only_sent,omitempty" doc:"Set the header only in requests that came with it"`
}

// AdminSecret is a named secret without its value.
type AdminSecret struct {
	OwnerID     string          `json:"owner_id"`
	Name        string          `json:"name"`
	Bindings    []SecretBinding `json:"bindings"`
	Env         []string        `json:"env"`
	Placeholder string          `json:"placeholder,omitempty"`
	Version     int64           `json:"version" doc:"Goes up with every write"`
	Unreadable  bool            `json:"unreadable,omitempty" doc:"It was stored with another cluster secret: write it again"`
	Rollout     *Rollout        `json:"rollout,omitempty" doc:"Only in the answers about one secret, not in the list"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// Rollout is how far a value is on its way into the sandboxes that use it.
type Rollout struct {
	Version   int64           `json:"version" doc:"Of the value that is being given out"`
	Sandboxes int             `json:"sandboxes" doc:"How many live ones use it"`
	Applied   int             `json:"applied" doc:"How many of them have this version, asleep ones included"`
	Pending   []string        `json:"pending" doc:"Those that wait for their node, at most 100"`
	Failed    []RolloutFailed `json:"failed" doc:"Those that can't take it, at most 100"`
}

type RolloutFailed struct {
	SandboxID string `json:"sandbox_id"`
	Error     string `json:"error"`
}

// PutSecretRequest is the body of PUT /admin/v1/owners/{owner}/secrets/{secret}.
type PutSecretRequest struct {
	Provider    string          `json:"provider,omitempty" enum:"anthropic,claude,gemini,github,openai,openrouter" doc:"A known API, in the place of bindings, env and placeholder"`
	Bindings    []SecretBinding `json:"bindings,omitempty" doc:"Where it goes. Needed without provider"`
	Env         []string        `json:"env,omitempty" doc:"Variables that hold the placeholder in the sandbox"`
	Placeholder string          `json:"placeholder,omitempty" doc:"At most 256 ASCII characters. Default: sp-proxy-managed"`
	Value       string          `json:"value" doc:"At most 64 KiB, on one line. No answer ever has it"`
	IfVersion   *int64          `json:"if_version,omitempty" doc:"Write only over this version. 0: only if there is none"`
}

// PutSecretValueRequest is the body of PUT
// /admin/v1/owners/{owner}/secrets/{secret}/value.
type PutSecretValueRequest struct {
	Value     string `json:"value" doc:"At most 64 KiB, on one line. No answer ever has it"`
	IfVersion *int64 `json:"if_version,omitempty" doc:"Write only over this version"`
}

// The states of an AdminNode.
const (
	NodeReady   = "ready"
	NodeOffline = "offline"
	NodeRevoked = "revoked"
)

// AdminNode is a node without its tokens.
type AdminNode struct {
	ID              string    `json:"id"`
	State           string    `json:"state" enum:"ready,offline,revoked" doc:"offline: no heartbeat for 30 seconds"`
	Cordoned        bool      `json:"cordoned" doc:"It gets no new sandboxes"`
	Runtime         string    `json:"runtime"`
	Version         string    `json:"version"`
	URL             string    `json:"url,omitempty" doc:"Not there: the node connects by a tunnel"`
	Capacity        int       `json:"capacity" doc:"0: no limit"`
	Sandboxes       int       `json:"sandboxes" doc:"Live ones on record"`
	CPUTemplate     string    `json:"cpu_template,omitempty"`
	SnapshotsShared bool      `json:"snapshots_shared"`
	Features        []string  `json:"features" doc:"What the node can do that older ones can't, by the names in docs/ADMIN-API.md"`
	LastHeartbeat   time.Time `json:"last_heartbeat"`
	TokenIssuedAt   time.Time `json:"token_issued_at"`
	CreatedAt       time.Time `json:"created_at"`
}

// UpdateNodeRequest is the body of PATCH /admin/v1/nodes/{node}.
type UpdateNodeRequest struct {
	Cordoned *bool `json:"cordoned,omitempty" doc:"true: it gets no new sandboxes"`
}

// JoinToken is a join token without the token itself.
type JoinToken struct {
	ID        string     `json:"id"`
	MaxUses   int        `json:"max_uses" doc:"0: no limit"`
	Uses      int        `json:"uses"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty" doc:"Not there: never"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// NewJoinToken is the only answer with a join token in it.
type NewJoinToken struct {
	JoinToken
	Token string `json:"token" doc:"Shown only here"`
}

// CreateJoinTokenRequest is the body of POST /admin/v1/join-tokens.
type CreateJoinTokenRequest struct {
	TTLSec  *int `json:"ttl_sec,omitempty" doc:"Default: 86400. 0: it never expires"`
	MaxUses int  `json:"max_uses,omitempty" doc:"Default: 0, no limit"`
}

// MaxTemplateDescription is how many characters the description of a template has.
const MaxTemplateDescription = 200

// CreateTemplateRequest is the body of POST /admin/v1/templates.
type CreateTemplateRequest struct {
	ID          string `json:"id" doc:"1 to 63 lowercase letters, digits, dots and dashes, beginning with a letter or a digit"`
	Description string `json:"description,omitempty" doc:"At most 200 characters on one line. Every API key can read it"`
	VCPUs       int    `json:"vcpus,omitempty" doc:"What a sandbox gets that asks for no size. Default: 1"`
	MemoryMiB   int    `json:"memory_mib,omitempty" doc:"Default: 512"`
	DiskMiB     int    `json:"disk_mib,omitempty" doc:"Default: 4096"`
}

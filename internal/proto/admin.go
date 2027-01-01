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
	Version           string    `json:"version"`
	Built             time.Time `json:"built,omitzero" doc:"The date of the version of the server. A node whose version is over 6 months older gets no new sandboxes. Not there: the server doesn't know it, and refuses no node for its age"`
	Region            string    `json:"region,omitempty" doc:"The region of the server, when it has one"`
	Features          []string  `json:"features" doc:"What this server implements, by the names in docs/ADMIN-API.md"`
	EventRetentionSec int       `json:"event_retention_sec" doc:"How long events are kept"`
	UsageGraceSec     int       `json:"usage_grace_sec" doc:"How long after its end an hour of usage still changes"`
}

// AdminKey is an API key without the key itself.
type AdminKey struct {
	ID         string     `json:"id"`
	OwnerID    string     `json:"owner_id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix" doc:"The beginning of the key, with its region and 9 characters after it"`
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
	// NodeDraining: it is about to stop and gets no new sandboxes.
	NodeDraining = "draining"
	// NodeClosed: it has not passed its entry test (sp node check) and gets no
	// new sandboxes until then.
	NodeClosed = "closed"
)

// AdminNode is a node without its tokens.
type AdminNode struct {
	ID              string     `json:"id"`
	OwnerID         string     `json:"owner_id,omitempty" doc:"Only sandboxes of this owner go there. Not there: a node for every owner"`
	State           string     `json:"state" enum:"ready,draining,closed,offline,revoked" doc:"draining: it is about to stop and gets no new sandboxes; closed: it gets none until it passes its entry test; offline: no heartbeat for 30 seconds"`
	Cordoned        bool       `json:"cordoned" doc:"It gets no new sandboxes"`
	Runtime         string     `json:"runtime"`
	Version         string     `json:"version"`
	Built           time.Time  `json:"built,omitzero" doc:"The date of its version. Not there: the node doesn't say"`
	TooOld          bool       `json:"too_old" doc:"Its version is over 6 months older than that of the server: it gets no new sandboxes, and those it has go on"`
	URL             string     `json:"url,omitempty" doc:"Not there: the node connects by a tunnel"`
	Capacity        int        `json:"capacity" doc:"0: no limit"`
	Sandboxes       int        `json:"sandboxes" doc:"Live ones on record"`
	CPUTemplate     string     `json:"cpu_template,omitempty" doc:"Of its processor: a sandbox with a memory only wakes on a node with the same"`
	SnapshotsShared bool       `json:"snapshots_shared"`
	Labels          NodeLabels `json:"labels,omitempty" doc:"provider, zone, kind (metal or vm) and pool, as far as somebody set them"`
	Features        []string   `json:"features" doc:"What the node can do that older ones can't, by the names in docs/ADMIN-API.md"`
	LastHeartbeat   time.Time  `json:"last_heartbeat"`
	TokenIssuedAt   time.Time  `json:"token_issued_at"`
	CreatedAt       time.Time  `json:"created_at"`
	// Resources are what it says that it has, nil when it doesn't.
	Resources *NodeResources `json:"resources,omitempty" doc:"What the node has. Not there: it is older, or its runtime doesn't know"`
	Taken     Room           `json:"taken" doc:"What its sandboxes on record take: those that run or are paused with their memory on the node"`
	Free      *NodeFree      `json:"free,omitempty" doc:"What is left for sandboxes. There with resources"`
	Sleep     *NodeSleep     `json:"sleep,omitempty" doc:"There while all of its sandboxes are to sleep, for a reboot"`
}

// The states of a NodeSleep.
const (
	NodeSleepAsked   = "asked"
	NodeSleepGoing   = "going"
	NodeSleepAsleep  = "asleep"
	NodeSleepRefused = "refused"
)

// NodeSleep is how far a node is with putting all of its sandboxes to sleep.
type NodeSleep struct {
	State   string    `json:"state" enum:"asked,going,asleep,refused" doc:"asked: the node hears of it with its next heartbeat; asleep: the machine can be rebooted; refused: see error"`
	Left    int       `json:"left" doc:"How many don't sleep yet"`
	Waiting []string  `json:"waiting,omitempty" doc:"Some of those"`
	Error   string    `json:"error,omitempty" doc:"Why the node doesn't do it"`
	AskedAt time.Time `json:"asked_at"`
	Until   time.Time `json:"until" doc:"Then it ends by itself, unless the node has restarted before"`
}

// NodeFree is what a node has left for sandboxes. It may have given out more
// than it does now: then this is 0.
type NodeFree struct {
	MemoryMiB *int64 `json:"memory_mib,omitempty" doc:"Not there: the node doesn't count it"`
	VCPUs     *int64 `json:"vcpus,omitempty" doc:"Not there: the node doesn't count them"`
	DiskMiB   *int64 `json:"disk_mib,omitempty" doc:"Not there: not known"`
}

// FreeOn is what n has left with taken on it.
func FreeOn(n NodeResources, taken Room) *NodeFree {
	left := func(all, taken int64) *int64 {
		if all == NotCounted {
			return nil
		}
		v := max(all-taken, 0)
		return &v
	}
	all := n.ForSandboxes()
	f := &NodeFree{MemoryMiB: left(all.MemoryMiB, taken.MemoryMiB), VCPUs: left(all.VCPUs, taken.VCPUs)}
	if n.DiskMiB > 0 {
		f.DiskMiB = left(n.DiskFreeMiB, n.KeepDiskMiB)
	}
	return f
}

// UpdateNodeRequest is the body of PATCH /admin/v1/nodes/{node}.
type UpdateNodeRequest struct {
	Cordoned *bool       `json:"cordoned,omitempty" doc:"true: it gets no new sandboxes"`
	Labels   *NodeLabels `json:"labels,omitempty" doc:"Replaces all of them. {} removes them"`
}

// JoinToken is a join token without the token itself.
type JoinToken struct {
	ID        string     `json:"id"`
	OwnerID   string     `json:"owner_id,omitempty" doc:"Nodes that join with it are those of this owner"`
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

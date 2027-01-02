// Package proto holds the JSON types and constants shared by the gateway,
// the node daemon (safepitd) and the guest-agent. It is the wire contract: every
// field here is part of the public or internal API documented in docs/API.md.
package proto

import (
	"errors"
	"fmt"
	"time"
)

// vsock ports used inside a NIC-less microVM. The guest has no network
// interface; everything goes through virtio-vsock.
const (
	// VsockControlPort is where the guest-agent serves its HTTP/JSON control API.
	VsockControlPort uint32 = 10000
	// VsockEgressPort is the host-side egress proxy the guest reaches out to.
	VsockEgressPort uint32 = 10001
	// VsockPreviewPort is where the guest-agent serves preview traffic,
	// forwarded to a TCP port on the guest's loopback.
	VsockPreviewPort uint32 = 10002
)

// HeaderPreviewPort tells the guest preview listener which loopback port to
// forward a request to.
const HeaderPreviewPort = "X-Safepit-Port"

// HeaderPreviewPath carries a preview request's path, escaped exactly as the
// browser sent it. The node's router would clean or decode the one in the URL
// ("//", "..", %2F).
const HeaderPreviewPath = "X-Safepit-Preview-Path"

// HeaderPreviewBrowser names the connection of a browser that asks for a preview
// over HTTP/2: the node lets a few of its requests at a time wait for the app.
const HeaderPreviewBrowser = "X-Safepit-Preview-Browser"

// HeaderNodeToken authenticates gateway -> node calls.
const HeaderNodeToken = "X-Safepit-Node-Token"

// HeaderTrace and HeaderTraceState carry the W3C trace context (traceparent,
// tracestate) from a gateway to its node. They are not the standard headers: a
// request for a sandbox keeps those of its client for the program there, and
// the node takes every X-Safepit- header out before the guest sees it.
const (
	HeaderTrace      = "X-Safepit-Trace"
	HeaderTraceState = "X-Safepit-Trace-State"
)

// HeaderNextCursor is on a page of GET /v1/sandboxes that is not the last: the
// cursor of the next one.
const HeaderNextCursor = "X-Safepit-Next-Cursor"

// Size of a sandbox whose create request names none.
const (
	DefaultVCPUs     = 1
	DefaultMemoryMiB = 512
	DefaultDiskMiB   = 4096
)

// Sandbox states.
const (
	StateCreating   = "creating"
	StateRunning    = "running"
	StatePaused     = "paused"
	StateHibernated = "hibernated"
	StateDestroyed  = "destroyed"
	StateError      = "error"
	// StateLost: the node restarted without the sandbox. There is nothing left
	// to resume; only the record remains, for a while.
	StateLost = "lost"
)

// Who paused a sandbox. One paused for being idle wakes on the next call; one
// that a client paused stays paused until a client resumes it.
const (
	PausedByIdle = "idle"
	PausedByUser = "user"
	// PausedBySuspension: nothing wakes it while its owner is suspended.
	PausedBySuspension = "suspended"
	// PausedByExit: its command ended (SandboxRun). A call wakes it, as after
	// PausedByIdle.
	PausedByExit = "exited"
	// PausedByMaxRun: it ran for as long as its owner may (MaxRun). A call wakes
	// it, as after PausedByIdle.
	PausedByMaxRun = "max_run"
)

// What a node can do that older ones can't (HeartbeatRequest.Features).
const (
	// NodeFeatureSuspend: PUT and DELETE /internal/v1/sandboxes/{id}/suspension.
	NodeFeatureSuspend = "suspend"
	// NodeFeatureUsage: HeartbeatRequest.Usage.
	NodeFeatureUsage = "usage"
	// NodeFeatureStates: HeartbeatRequest.States, HeldSandboxes.States, and
	// HeaderActor, which an older node would pass on to the sandbox.
	NodeFeatureStates = "states"
	// NodeFeatureAttribution: HeaderBy, likewise.
	NodeFeatureAttribution = "attribution"
	// NodeFeatureAgentAccounts: Credential.Files, Allow and Gone.
	NodeFeatureAgentAccounts = "agent_accounts"
	// NodeFeatureRun: NodeCreateRequest.Run.
	NodeFeatureRun = "run"
	// NodeFeatureMove: the calls of move.go, and HeartbeatRequest.Moves.
	NodeFeatureMove = "move"
	// NodeFeatureGuard: PUT /internal/v1/sandboxes/{id}/guard.
	NodeFeatureGuard = "guard"
	// NodeFeatureGuardTimes: NodeGuard.IdlePauseSec, IdlePause and MaxRun, and an
	// IdlePauseSec of -1.
	NodeFeatureGuardTimes = "guard_times"
	// NodeFeatureGuardCPU: NodeGuard.CPU.
	NodeFeatureGuardCPU = "guard_cpu"
	// NodeFeatureGuardEgress: NodeGuard.Egress, and usage that has all that leaves.
	NodeFeatureGuardEgress = "guard_egress"
	// NodeFeatureResources: the node says what it has (NodeResources), where its
	// runtime knows, and refuses with CodeNodeFull what doesn't fit.
	NodeFeatureResources = "resources"
	// NodeFeatureSealed: the SnapshotKey in calls about snapshots, and
	// snapshots that are sealed with one.
	NodeFeatureSealed = "sealed"
	// NodeFeatureSleeps: the node says how its sandboxes sleep (SleepsRequest), and
	// the steps take and forget of a move.
	NodeFeatureSleeps = "sleeps"
	// NodeFeatureSleepAll: HeartbeatResponse.SleepAll.
	NodeFeatureSleepAll = "sleep_all"
	// NodeFeatureSpaces: the calls of spaces.go.
	NodeFeatureSpaces = "spaces"
	// NodeFeatureRevert: ResizeRequest.RevertAfterSec.
	NodeFeatureRevert = "revert"
)

// NodeFeatures are those of this version.
var NodeFeatures = []string{NodeFeatureSuspend, NodeFeatureUsage, NodeFeatureStates, NodeFeatureAttribution, NodeFeatureAgentAccounts, NodeFeatureRun, NodeFeatureGuard, NodeFeatureGuardTimes, NodeFeatureGuardCPU, NodeFeatureGuardEgress, NodeFeatureMove, NodeFeatureResources, NodeFeatureSealed, NodeFeatureSleeps, NodeFeatureSpaces, NodeFeatureSleepAll, NodeFeatureRevert}

// ---- Public API ----

// CreateSandboxRequest is the body of POST /v1/sandboxes.
type CreateSandboxRequest struct {
	Template   string            `json:"template,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	VCPUs      int               `json:"vcpus,omitempty"`
	MemoryMiB  int               `json:"memory_mib,omitempty"`
	DiskMiB    int               `json:"disk_mib,omitempty"`
	Egress     *EgressPolicy     `json:"egress,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	// PreviewAuth selects preview access: "public" (default, URL-only) or
	// "token" (signed ?safepit_token= on first visit, then a host cookie).
	PreviewAuth string `json:"preview_auth,omitempty"`
	// AgentAuth names the coding agents (claude, codex, opencode, agy) that
	// start logged in, with the session kept by `sp agent login`.
	AgentAuth []string `json:"agent_auth,omitempty"`
	// Snapshot is the id or the name of a snapshot to start from, in the place
	// of a template.
	Snapshot string `json:"snapshot,omitempty"`
	Name     string `json:"name,omitempty" doc:"For people: 1 to 100 characters on one line. It need not be unique"`
	// IdlePauseSec is IdleLimits.IdlePauseSec.
	IdlePauseSec int `json:"idle_pause_sec,omitempty"`
	// Run is started with the sandbox, as one operation.
	Run *RunRequest `json:"run,omitempty" doc:"Start this command with the sandbox, as one operation"`
	// QueueSec is how long it may wait for a free place.
	QueueSec int `json:"queue_sec,omitempty"`
	// Placement is whose nodes it runs on: PlacementOwn, PlacementShared, or left
	// out for the first when the owner has one that is ready.
	Placement string `json:"placement,omitempty"`
	// BurstVCPUs is how many vCPUs it may use while its node has CPU time to spare.
	BurstVCPUs int `json:"burst_vcpus,omitempty"`
}

// The values of CreateSandboxRequest.Placement.
const (
	PlacementOwn    = "own"
	PlacementShared = "shared"
)

// The bounds of CreateSandboxRequest.QueueSec.
const (
	MinQueueSec = 60
	MaxQueueSec = 86400
)

// SandboxQueue is the place of a sandbox that waits to be started.
type SandboxQueue struct {
	Position  int       `json:"position" doc:"1 for the next one of the owner. One that only its key holds back lets others pass"`
	ExpiresAt time.Time `json:"expires_at" doc:"It is deleted then, if it still waits"`
}

// Sandbox is what the public API returns for a sandbox.
type Sandbox struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Template    string `json:"template"`
	NodeID      string `json:"node_id"`
	Runtime     string `json:"runtime"`
	State       string `json:"state"`
	StateReason string `json:"state_reason,omitempty"` // why it is lost or can't be used, when its node knows
	// PauseReason is one of PausedBy*, for a paused or hibernated sandbox. Only
	// GET /v1/sandboxes/{id}, pause and resume tell it.
	PauseReason string            `json:"pause_reason,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	ExpiresAt   *time.Time        `json:"expires_at,omitempty"`
	PreviewAuth string            `json:"preview_auth,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	AgentAuth   []string          `json:"agent_auth,omitempty"`
	// AgentAccounts are the accounts for coding agents that it uses.
	AgentAccounts []SandboxAccount `json:"agent_accounts,omitempty"`
	// Run is the command that it was made to run.
	Run *SandboxRun `json:"run,omitempty" doc:"The command that it was made to run"`
	// Queue is there in the state "queued".
	Queue *SandboxQueue `json:"queue,omitempty" doc:"Its place, while its state is queued"`
	// Rebuild is the last rebuild, as long as the node remembers it. Only
	// GET /v1/sandboxes/{id} and the call that starts one tell it.
	Rebuild *Rebuild `json:"rebuild,omitempty"`
	// Size is what it has, NextSize what it gets when it next starts from its
	// disk. A node whose runtime can resize tells both, like Rebuild; without it
	// Size is what the gateway last knew, nil for a sandbox from before that.
	Size     *Size `json:"size,omitempty"`
	NextSize *Size `json:"next_size,omitempty"`
	// SizeRevert is there while it is larger for a while.
	SizeRevert *SizeRevert `json:"size_revert,omitempty" doc:"It has its size only for a while, and gets this back. Only in GET /v1/sandboxes/{id} and the answer of a resize"`
	// What it was made with, for keys without a policy: the key (that of the fork,
	// for one), the sandbox it is a fork of, the snapshot it started from. The
	// last two may be gone.
	KeyID    string        `json:"key_id,omitempty" doc:"The API key that made it, for the admin token and keys without a policy. Not there: the admin token did"`
	ParentID string        `json:"parent_id,omitempty" doc:"The sandbox that it is a fork of. Not for keys with a policy"`
	Snapshot string        `json:"snapshot,omitempty" doc:"Id of the snapshot that it started from. Not for keys with a policy"`
	Usage    *SandboxUsage `json:"usage,omitempty" doc:"Only in GET /v1/sandboxes/{id}. Not there: its node is too old to count"`
	// RunEndsAt is there while it runs, for an owner with max_run.
	RunEndsAt *time.Time `json:"run_ends_at,omitempty" doc:"When it is paused, unless it is called before that. Only in GET /v1/sandboxes/{id}, while it runs, and with max_run"`
	// CPULimit is there for an owner with cpu: shared.
	CPULimit *CPULimit `json:"cpu_limit,omitempty" doc:"Only in GET /v1/sandboxes/{id}, and while it has fewer vCPUs than its size says"`
	// BurstVCPUs is there while it may use more than its size.
	BurstVCPUs int `json:"burst_vcpus,omitempty" doc:"Only in GET /v1/sandboxes/{id}, and while it may use more vCPUs than its size says: so many"`
	IdleLimits
}

// RebuildRequest is the body of POST /v1/sandboxes/{id}/rebuild.
type RebuildRequest struct {
	// Keep are absolute paths whose files go along to the new image, besides
	// RebuildKeeps.
	Keep []string `json:"keep,omitempty"`
}

// RebuildKeeps is what every rebuild takes along: the homes, the code and the
// SSH host key that editors know the sandbox by.
var RebuildKeeps = []string{"/home", "/root", "/workspace", "/etc/ssh/dev-ssh"}

// Rebuild is how the rebuild of a sandbox goes, or went.
type Rebuild struct {
	// Kind is RebuildResize for a restart in a new size, which keeps every
	// file, and empty for a rebuild from the template.
	Kind        string     `json:"kind,omitempty"`
	State       string     `json:"state"`                  // RebuildRunning | RebuildDone | RebuildFailed
	Step        string     `json:"step,omitempty"`         // what it does now, or where it failed
	CopiedBytes int64      `json:"copied_bytes,omitempty"` // of the kept files, as a tar
	Error       string     `json:"error,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
}

// The states of a Rebuild. After RebuildFailed the sandbox has its old system.
const (
	RebuildRunning = "running"
	RebuildDone    = "done"
	RebuildFailed  = "failed"
)

// IdleLimits are a sandbox's own limits on being idle: the time since the last
// call to it.
type IdleLimits struct {
	// IdlePauseSec: paused after this long, unless something still runs in it.
	// 0 = as its node does, NeverPause = never.
	IdlePauseSec int `json:"idle_pause_sec,omitempty"`
	// IdleDeleteSec: deleted after this long, once it is paused. 0 = never.
	IdleDeleteSec int `json:"idle_delete_sec,omitempty"`
}

// NeverPause is an IdleLimits.IdlePauseSec.
const NeverPause = -1

// The time a lease may last, in seconds.
const (
	MinLeaseSec = 30
	MaxLeaseSec = 3600
)

// LeaseRequest is the body of PUT /v1/sandboxes/{id}/leases/{lease_id}.
type LeaseRequest struct {
	TTLSec int `json:"ttl_sec"`
}

// Lease keeps a sandbox from being paused for being idle until it expires, is
// renewed (another PUT) or deleted.
type Lease struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandbox_id"`
	TTLSec    int       `json:"ttl_sec"`
	ExpiresAt time.Time `json:"expires_at"` // by the clock of the node
}

// CheckLease refuses a lease ID that is too long or has other characters than
// letters, digits and . _ -, and a time out of range.
func CheckLease(id string, ttlSec int) error {
	if id == "" || len(id) > 64 {
		return errors.New("a lease id has 1 to 64 characters")
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return errors.New("a lease id has only letters, digits, '.', '_' and '-'")
		}
	}
	if ttlSec < MinLeaseSec || ttlSec > MaxLeaseSec {
		return fmt.Errorf("ttl_sec must be from %d to %d", MinLeaseSec, MaxLeaseSec)
	}
	return nil
}

// ForkRequest is the body of POST /v1/sandboxes/{id}/fork.
type ForkRequest struct {
	Metadata map[string]string `json:"metadata,omitempty"`
	// Count is how many copies to make, up to MaxForks: all of them or none.
	// With it the answer is a list.
	Count int `json:"count,omitempty"`
	// Elsewhere is ForkElsewhere or empty: only on the node of the source.
	Elsewhere string `json:"elsewhere,omitempty"`
}

// EgressPolicy decides what a sandbox may reach and which credentials the
// proxy adds on its behalf. Credentials never enter the VM.
type EgressPolicy struct {
	// AllowDomains: exact hosts ("api.github.com"), suffix wildcards
	// ("*.githubusercontent.com") or "*" for everything. Empty = deny all.
	AllowDomains []string `json:"allow_domains"`
	// Credentials are headers injected by the proxy for matching hosts.
	Credentials []Credential `json:"credentials,omitempty"`
	// BlockPrivate refuses destinations that resolve to loopback, private or
	// link-local addresses. Without a value it is on, unless who runs the
	// node chose otherwise (sp server|join --egress-allow-private).
	BlockPrivate *bool `json:"block_private,omitempty"`
	// UpgradeHTTPS lists hosts (same patterns as AllowDomains) whose plain
	// http:// requests through the proxy are sent upstream as https://, so
	// SDKs configured with an http base URL get credentials injected without
	// TLS interception.
	UpgradeHTTPS []string `json:"upgrade_https,omitempty"`
	// InterceptTLS makes the sandbox trust its proxy's CA from the start.
	// Credentials do that by themselves, and false doesn't turn it off: the
	// proxy always terminates the TLS of hosts with credentials, to add them,
	// and never that of the others.
	InterceptTLS bool `json:"intercept_tls,omitempty"`
}

// PrivateBlocked reports whether the policy refuses private addresses: it does
// unless it says block_private: false.
func (p *EgressPolicy) PrivateBlocked() bool { return p.BlockPrivate == nil || *p.BlockPrivate }

// Intercepts reports whether the sandbox has to trust its proxy's CA.
func (p *EgressPolicy) Intercepts() bool { return p.InterceptTLS || len(p.Credentials) > 0 }

// Credential is one header the egress proxy sets for a domain.
type Credential struct {
	Domain string `json:"domain"`
	Header string `json:"header"`
	Value  string `json:"value"`
	// AllowHTTP lets the header travel in clear text. Without it a plain
	// http:// request to the domain is refused.
	AllowHTTP bool `json:"allow_http,omitempty"`
	// Secret names a secret of the server. In a request the domain, the header
	// and the value are taken from it and stay empty here; on the record of a
	// sandbox it says where they are from. A node doesn't get it.
	Secret string `json:"secret,omitempty"`
	// Env, never in a request, is what the sandbox gets instead of the value: a
	// placeholder in each variable of the secret.
	Env map[string]string `json:"env,omitempty"`
	// OnlySent, never in a request, sets the header only in requests that came
	// with it. The authentication of others is removed all the same. A node
	// older than this field sets it always.
	OnlySent bool `json:"only_sent,omitempty"`
	// Gone, never in a request, is for a secret that was deleted: requests to the
	// domain are refused. A node older than this field sends Value, which then
	// says nothing.
	Gone bool `json:"gone,omitempty"`
	// Allow, never in a request, lets the sandbox reach Domain though
	// AllowDomains doesn't have it.
	Allow bool `json:"allow,omitempty"`
	// Shown, never in a request, is for a value that is no secret from the
	// sandbox, such as the id of an account: it stays in the answers of servers,
	// whose clients look for it there. A node older than this field masks it.
	Shown bool `json:"shown,omitempty"`
	// Files, never in a request, are Env for programs that look for their login
	// in a file. They hold a placeholder, not the value.
	Files []PlaceholderFile `json:"files,omitempty"`
}

// PlaceholderFile is a file in the home directories of a sandbox, which only
// their user can read.
type PlaceholderFile struct {
	Path string `json:"path"` // under the home directory
	Data string `json:"data"`
	// Merge: Data is a JSON object, whose keys are set in the one that the file
	// has. Without it, or when the file has none, the file becomes Data.
	Merge bool `json:"merge,omitempty"`
}

// PlaceholdersRequest is the body of the guest's PUT /v1/placeholders.
type PlaceholdersRequest struct {
	Files []PlaceholderFile `json:"files"`
}

// EgressInfo is a sandbox's egress policy as the API shows it: a credential is
// named, its value is never given back.
type EgressInfo struct {
	AllowDomains []string         `json:"allow_domains"`
	Credentials  []CredentialInfo `json:"credentials"`
	BlockPrivate *bool            `json:"block_private,omitempty"`
	UpgradeHTTPS []string         `json:"upgrade_https,omitempty"`
	InterceptTLS bool             `json:"intercept_tls,omitempty"`
}

// CredentialInfo is a Credential without its value.
type CredentialInfo struct {
	Domain    string `json:"domain"`
	Header    string `json:"header"`
	AllowHTTP bool   `json:"allow_http,omitempty"`
	// Secret, in the policy of a sandbox, is the named secret that it is from.
	// One sent by value has none, nor has one that the caller may not use.
	Secret string `json:"secret,omitempty"`
	// Gone says that the secret was deleted: requests to the domain are refused.
	Gone bool `json:"gone,omitempty"`
}

// SecretInfo is a secret of the server without its value: where the value may
// go, and the variables that hold a placeholder in the sandboxes that use it.
type SecretInfo struct {
	Name     string           `json:"name"`
	Bindings []CredentialInfo `json:"bindings"`
	Env      []string         `json:"env"`
}

// EgressPatch is the body of PATCH /v1/sandboxes/{id}/egress. A field that is
// there replaces that part of the policy, the others stay as they are.
type EgressPatch struct {
	AllowDomains *[]string     `json:"allow_domains,omitempty"`
	Credentials  *[]Credential `json:"credentials,omitempty"`
	BlockPrivate *bool         `json:"block_private,omitempty"`
	UpgradeHTTPS *[]string     `json:"upgrade_https,omitempty"`
	InterceptTLS *bool         `json:"intercept_tls,omitempty"`
}

// MCPToken opens the MCP endpoint of one sandbox and nothing else. The token is
// shown only once.
type MCPToken struct {
	ID        string `json:"id"`
	Token     string `json:"token"`
	SandboxID string `json:"sandbox_id"`
}

// KeyPolicy is what the operator lets an API key do. A key that has one sees
// only the sandboxes it made, and no request can go past these limits.
type KeyPolicy struct {
	// Egress is what a sandbox of the key gets when the request has no egress
	// policy, and the most one can ask for. nil = the server's default. It
	// can't hold credentials.
	Egress *EgressPolicy `json:"egress,omitempty"`
	// Secrets names the secrets of the key's owner that its sandboxes may use.
	// One made without an egress policy uses them all.
	Secrets []string `json:"secrets,omitempty"`
	// AgentAccounts are the accounts for coding agents, as agent=name, that
	// agent_auth may name.
	AgentAccounts []string `json:"agent_accounts,omitempty"`
	// MaxConcurrent caps the live sandboxes of the key, paused and hibernated
	// ones included (0 = no limit).
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// IdlePauseSec pauses a sandbox after that long without activity (0 = as
	// its node does by default).
	IdlePauseSec int `json:"idle_pause_sec,omitempty"`
	// IdleDeleteSec deletes a sandbox after that long without activity (0 =
	// never).
	IdleDeleteSec int `json:"idle_delete_sec,omitempty"`
	// MaxTTLSec is the longest timeout_sec, and the one of a request without
	// it (0 = no limit).
	MaxTTLSec int `json:"max_ttl_sec,omitempty"`
}

// ---- Guest-agent API (also proxied 1:1 by the public API) ----

// ExecRequest runs a command inside the sandbox.
type ExecRequest struct {
	// Cmd is argv. Either Cmd or Shell must be set.
	Cmd []string `json:"cmd,omitempty"`
	// Shell is run with /bin/sh -c.
	Shell string `json:"shell,omitempty"`
	Cwd   string `json:"cwd,omitempty"`
	// User is the name of the user to run as (default: root), whose home is
	// then also the default Cwd.
	User       string            `json:"user,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Stdin      string            `json:"stdin,omitempty"`
	Background bool              `json:"background,omitempty"`
	TimeoutMs  int               `json:"timeout_ms,omitempty"`
	// WaitMs, on a foreground command that isn't streamed, is how long to wait
	// for its end. One that still runs then goes on as a background process:
	// the answer has Running, its PID and what it printed so far.
	WaitMs int `json:"wait_ms,omitempty"`
}

// PTYStartRequest starts a command in a terminal of its own. It is the first
// message of GET /v1/sandboxes/{id}/pty.
type PTYStartRequest struct {
	// Cmd is argv. Without Cmd and Shell it is an interactive login shell.
	Cmd []string `json:"cmd,omitempty"`
	// Shell is run with /bin/sh -c.
	Shell string            `json:"shell,omitempty"`
	Cwd   string            `json:"cwd,omitempty"`
	Env   map[string]string `json:"env,omitempty"`
	User  string            `json:"user,omitempty"` // as in ExecRequest
	Rows  uint16            `json:"rows,omitempty"` // default 24
	Cols  uint16            `json:"cols,omitempty"` // default 80
	Term  string            `json:"term,omitempty"` // default xterm-256color
}

// ExecResult is the answer of a foreground (non-streaming) exec, or the PID
// of a background one.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	PID      int    `json:"pid,omitempty"`
	// Running: the command outlived WaitMs and goes on as process PID.
	Running    bool  `json:"running,omitempty"`
	DurationMs int64 `json:"duration_ms"`
	TimedOut   bool  `json:"timed_out,omitempty"`
	// OOMKilled: the sandbox ran out of memory and its kernel killed the command.
	OOMKilled bool `json:"oom_killed,omitempty"`
	// OOMKills is how many processes of the sandbox its kernel killed for memory
	// while the command ran: the command, a child of it, or another one.
	OOMKills int `json:"oom_kills,omitempty"`
	// Truncated: stdout or stderr went over the limit. Its beginning and its end
	// are here, with a line between them that says how much is missing.
	Truncated bool   `json:"truncated,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ExecEvent is one Server-Sent Event of a streaming exec
// (Accept: text/event-stream). Type is the SSE event name.
type ExecEvent struct {
	Type     string `json:"type"` // stdout | stderr | exit | error
	Data     string `json:"data,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	// OOMKilled and OOMKills are only on exit, as in ExecResult.
	OOMKilled bool `json:"oom_killed,omitempty"`
	OOMKills  int  `json:"oom_kills,omitempty"`
}

// FileEntry is one item of a directory listing.
type FileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	IsDir   bool      `json:"is_dir"`
	ModTime time.Time `json:"mod_time"`
}

// TreeEntry is a FileEntry of a listing with ?tree=1.
type TreeEntry struct {
	FileEntry
	// Entries is what is in this directory. Without it the directory has to be
	// listed by itself.
	Entries []TreeEntry `json:"entries,omitzero"`
}

// ArchiveRequest asks for several small files in one answer, as a tar.
type ArchiveRequest struct {
	Paths []string `json:"paths"`
}

// ArchiveWritten is how many files of an archive were written: all of them.
type ArchiveWritten struct {
	Files int `json:"files"`
}

// ArchiveFileSize is the largest file that an archive of POST …/files/archive
// has.
const ArchiveFileSize = 256 << 10

// Process is a background process tracked by the guest-agent.
type Process struct {
	PID       int        `json:"pid"`
	Cmd       []string   `json:"cmd"`
	StartedAt time.Time  `json:"started_at"`
	Running   bool       `json:"running"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	ExitCode  int        `json:"exit_code"`
	OOMKilled bool       `json:"oom_killed,omitempty"` // as in ExecResult
	OOMKills  int        `json:"oom_kills,omitempty"`  // so far, while it runs
	TimedOut  bool       `json:"timed_out,omitempty"`  // killed after the timeout_ms of its exec
}

// GuestStatus drives auto-pause: a sandbox is idle only when nothing is in
// flight and no background process runs.
type GuestStatus struct {
	InFlight     int       `json:"in_flight"`
	Background   int       `json:"background"`
	UptimeMs     int64     `json:"uptime_ms"`
	LastActivity time.Time `json:"last_activity"`
	Version      string    `json:"version"`
	// StartHooks is StartHooksPending until the template's services were
	// started. An agent too old for IdentityRequest.HoldStart says nothing.
	StartHooks string `json:"start_hooks,omitempty"`
	// The memory of a guest with a kernel of its own, and what its programs use of
	// it, without what the kernel would give them if they asked.
	MemoryMiB     int `json:"memory_mib,omitempty"`
	MemoryUsedMiB int `json:"memory_used_mib,omitempty"`
}

// The values of GuestStatus.StartHooks.
const (
	StartHooksPending = "pending"
	StartHooksRan     = "ran"
)

// SyncRequest is the body of POST /v1/system/sync: the current wall clock
// and fresh entropy the host pushes to a guest after restore or fork.
// Entropy is base64 in JSON ([]byte).
type SyncRequest struct {
	UnixNano int64  `json:"unix_nano"`
	Entropy  []byte `json:"entropy,omitempty"`
}

// SyncResponse reports what POST /v1/system/sync changed in the guest.
type SyncResponse struct {
	ClockSet bool `json:"clock_set"`
	Reseeded bool `json:"reseeded"`
}

// TrimRequest is the body of POST /v1/system/trim: tell the disk which blocks of
// the root filesystem are free, for LimitMs at most.
type TrimRequest struct {
	LimitMs int64 `json:"limit_ms"`
}

// TrimResponse is what a trim did. The guest kernel remembers what it told the
// disk, so one that ran out of time goes on where it was the next time.
type TrimResponse struct {
	Supported bool  `json:"supported"` // the disk takes discards
	Done      bool  `json:"done"`      // all of the filesystem, in time
	Bytes     int64 `json:"bytes"`     // told to be free, not all of them in use on the host
}

// IdentityRequest is the body of POST /v1/identity: everything that makes a VM
// restored from a template snapshot unlike the others restored from it.
type IdentityRequest struct {
	Hostname string            `json:"hostname"`
	UnixNano int64             `json:"unix_nano"`
	Entropy  []byte            `json:"entropy"` // at least 32 bytes
	Env      map[string]string `json:"env,omitempty"`
	CA       []byte            `json:"ca,omitempty"` // egress CA, PEM
	// HoldStart leaves the template's services for the next PUT /v1/env: the
	// sandbox gets files first.
	HoldStart bool `json:"hold_start,omitempty"`
}

// ---- Internal API: gateway <-> node ----

// NodeCreateRequest is POST /internal/v1/sandboxes on a node.
type NodeCreateRequest struct {
	ID        string            `json:"id"`
	Template  string            `json:"template"`
	Env       map[string]string `json:"env,omitempty"`
	VCPUs     int               `json:"vcpus,omitempty"`
	MemoryMiB int               `json:"memory_mib,omitempty"`
	DiskMiB   int               `json:"disk_mib,omitempty"`
	Egress    *EgressPolicy     `json:"egress,omitempty"`
	Auth      []AuthBundle      `json:"auth,omitempty"`
	Run       *RunRequest       `json:"run,omitempty"`
	// Key opens the named snapshot that it starts from, which must be sealed
	// with it.
	Key SnapshotKey `json:"key,omitempty"`
	// BurstVCPUs is CreateSandboxRequest.BurstVCPUs. An older node ignores it.
	BurstVCPUs int `json:"burst_vcpus,omitempty"`
	IdleLimits
}

// AuthBundle is the session of one coding agent, as its own files. Without
// files it only prepares the place where a login will write them.
type AuthBundle struct {
	Agent string              `json:"agent"`
	Files map[string]AuthFile `json:"files,omitempty"`
}

// AuthFile is one file of an AuthBundle.
type AuthFile struct {
	Data    []byte    `json:"data"`
	ModTime time.Time `json:"mod_time"`
}

// AuthProfile is one login in the answer of GET /v1/auth-profiles. The session
// itself is never in an answer.
type AuthProfile struct {
	Agent string `json:"agent"`
	// Exclusive: only one sandbox at a time can have it.
	Exclusive bool `json:"exclusive"`
	// Sandboxes were started with a login for this agent.
	Sandboxes []string  `json:"sandboxes"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AuthCommitRequest is POST /v1/auth-profiles/{agent}/commit: keep the session
// made in this login sandbox.
type AuthCommitRequest struct {
	SandboxID string `json:"sandbox_id"`
}

// AuthTokenRequest is PUT /v1/auth-profiles/claude.
type AuthTokenRequest struct {
	SetupToken string `json:"setup_token"`
}

// AuthLogout answers DELETE /v1/auth-profiles/{agent}: the sandboxes that had
// the login, by whether it was removed from them.
type AuthLogout struct {
	Wiped  []string `json:"wiped"`
	Failed []string `json:"failed"`
}

// NodeForkRequest is POST /internal/v1/sandboxes/{id}/fork on a node.
type NodeForkRequest struct {
	NewID string `json:"new_id"`
	// Egress is the policy of the copy. nil = the one the source has now.
	Egress *EgressPolicy `json:"egress,omitempty"`
	IdleLimits
}

// NodeExpireIdleRequest is POST /internal/v1/sandboxes/{id}/expire-idle on a
// node: destroy the sandbox if it is paused or hibernated and nobody called it
// for this long. The answer is 204 only when it is gone; 409 when it isn't idle.
type NodeExpireIdleRequest struct {
	IdleSec int `json:"idle_sec"`
}

// NodeSnapshotRequest is POST /internal/v1/sandboxes/{id}/snapshot on a
// node: snapshot the sandbox to the shared store under
// sandboxes/<new_id>/fork/ for a cross-node fork.
type NodeSnapshotRequest struct {
	NewID string `json:"new_id"`
	// Key seals it. It is for this fork only.
	Key SnapshotKey `json:"key,omitempty"`
}

// NodeSnapshotResponse is the result of the node snapshot endpoint. The spec
// fields let the destination node restore the child with the same
// environment and egress policy as the source.
type NodeSnapshotResponse struct {
	ManifestPrefix string            `json:"manifest_prefix"`
	Env            map[string]string `json:"env,omitempty"`
	VCPUs          int               `json:"vcpus,omitempty"`
	MemoryMiB      int               `json:"memory_mib,omitempty"`
	DiskMiB        int               `json:"disk_mib,omitempty"`
	SizeRevert     *SizeRevert       `json:"size_revert,omitempty"`
	Egress         *EgressPolicy     `json:"egress,omitempty"`
}

// NodeRestoreRequest is POST /internal/v1/sandboxes/restore on a node:
// restore a new sandbox from a manifest in the shared snapshot store.
type NodeRestoreRequest struct {
	ID             string            `json:"id"`
	Template       string            `json:"template"`
	Env            map[string]string `json:"env,omitempty"`
	VCPUs          int               `json:"vcpus,omitempty"`
	MemoryMiB      int               `json:"memory_mib,omitempty"`
	DiskMiB        int               `json:"disk_mib,omitempty"`
	SizeRevert     *SizeRevert       `json:"size_revert,omitempty"`
	Egress         *EgressPolicy     `json:"egress,omitempty"`
	ManifestPrefix string            `json:"manifest_prefix"`
	// KeepSnapshot: others start from it too, so a node where the restore fails
	// leaves it for who asked.
	KeepSnapshot bool `json:"keep_snapshot,omitempty"`
	// Key opens the snapshot, which must be sealed with it.
	Key SnapshotKey `json:"key,omitempty"`
	IdleLimits
}

// NodeSandbox is a node's view of one sandbox.
type NodeSandbox struct {
	ID             string    `json:"id"`
	State          string    `json:"state"`
	Runtime        string    `json:"runtime"`
	PauseReason    string    `json:"pause_reason,omitempty"` // PausedBy*; "" when it runs or nobody knows
	LastActive     time.Time `json:"last_active"`
	EgressBytesIn  int64     `json:"egress_bytes_in,omitempty"`  // upstream -> guest
	EgressBytesOut int64     `json:"egress_bytes_out,omitempty"` // guest -> upstream
	// AgentAuth are the agents of NodeCreateRequest.Auth. A node that is too
	// old to know them says nothing.
	AgentAuth  []string    `json:"agent_auth,omitempty"`
	Rebuild    *Rebuild    `json:"rebuild,omitempty"`
	Size       *Size       `json:"size,omitempty"`
	NextSize   *Size       `json:"next_size,omitempty"`
	SizeRevert *SizeRevert `json:"size_revert,omitempty"`
	Run        *SandboxRun `json:"run,omitempty"`
	// StateReason, with StateError, is why nobody can use the sandbox although
	// its VM runs: the node can't use its record. The state on the gateway's
	// record stays the one from before: another version of the node may take the
	// sandbox back.
	StateReason string `json:"state_reason,omitempty"`
	// RunEndsAt, with NodeGuard.MaxRun: when it is paused, as things are now.
	RunEndsAt  *time.Time `json:"run_ends_at,omitempty"`
	CPULimit   *CPULimit  `json:"cpu_limit,omitempty"`
	BurstVCPUs int        `json:"burst_vcpus,omitempty"`
	// IdlePauseSec is what holds, NeverPause for never; nil when nobody set
	// anything.
	IdlePauseSec *int `json:"idle_pause_sec,omitempty"`
}

// RegisterNodeRequest is sent by `sp join` (outbound) to the gateway.
type RegisterNodeRequest struct {
	ID              string `json:"id"`
	URL             string `json:"url"`
	Runtime         string `json:"runtime"`
	Capacity        int    `json:"capacity"`
	Version         string `json:"version"`
	CPUTemplate     string `json:"cpu_template,omitempty"`
	SnapshotsShared bool   `json:"snapshots_shared,omitempty"`
	// SandboxIDs lists every sandbox the node holds, in any state. An empty
	// list means none; nil means the node is too old to say.
	SandboxIDs *[]string `json:"sandbox_ids,omitempty"`
	// Features is what the node can do, one of NodeFeature* each.
	Features []string `json:"features,omitempty"`
	// Resources is nil when the node doesn't know what it has.
	Resources *NodeResources `json:"resources,omitempty"`
	// Built is version.Built in RFC 3339, "" when the node doesn't know.
	Built string `json:"built,omitempty"`
	// Closed: the node takes no new sandboxes until it passed its entry test. A
	// gateway that doesn't know it finds out when the node refuses one.
	Closed bool `json:"closed,omitempty"`
	// Labels count until somebody sets others at the gateway. nil: the node was
	// told none.
	Labels NodeLabels `json:"labels,omitempty"`
}

// NodeSleepAll is how far a node is with the HeartbeatResponse.SleepAll that it
// was told: it puts all of its sandboxes to sleep and lets none wake.
type NodeSleepAll struct {
	ID string `json:"id"`
	// Left is how many don't sleep yet, and Waiting are some of them.
	Left    int      `json:"left"`
	Waiting []string `json:"waiting,omitempty"`
	// Error is why the node doesn't do it at all.
	Error string `json:"error,omitempty"`
}

// RegisterNodeResponse carries the token the gateway will present to the node.
type RegisterNodeResponse struct {
	NodeToken           string `json:"node_token"`
	HeartbeatIntervalS  int    `json:"heartbeat_interval_s"`
	HeartbeatIntervalMs int    `json:"heartbeat_interval_ms,omitempty"`
	// Labels are those that the node has at the gateway. A gateway from before
	// labels says none.
	Labels NodeLabels `json:"labels,omitempty"`
}

// HeartbeatRequest is POST /internal/v1/nodes/{id}/heartbeat.
type HeartbeatRequest struct {
	Sandboxes       int    `json:"sandboxes"`
	CPUTemplate     string `json:"cpu_template,omitempty"`
	SnapshotsShared bool   `json:"snapshots_shared,omitempty"`
	// SandboxIDs, Features, Resources and Built are the same as in
	// RegisterNodeRequest.
	SandboxIDs *[]string      `json:"sandbox_ids,omitempty"`
	Features   []string       `json:"features,omitempty"`
	Resources  *NodeResources `json:"resources,omitempty"`
	Built      string         `json:"built,omitempty"`
	// SleepAll is nil when the node wasn't told to.
	SleepAll *NodeSleepAll `json:"sleep_all,omitempty"`
	// Stored is how many bytes each hibernated sandbox takes in the snapshot
	// store. Nil means that the node is too old to say.
	Stored map[string]int64 `json:"stored"`
	// Usage is what changed since the gateway last answered with UsageTaken.
	Usage *NodeUsage `json:"usage,omitempty"`
	// States are those of its sandboxes. It leaves out those that are changing
	// now, and all of them while the gateway doesn't have all of its events.
	States map[string]string `json:"states,omitempty"`
	// Draining: the node stops soon and takes no new sandboxes. A gateway that
	// doesn't know it finds out when the node refuses one.
	Draining bool `json:"draining,omitempty"`
	// Closed is the same as in RegisterNodeRequest.
	Closed bool `json:"closed,omitempty"`
	// Moves are the moves that the node is in, out or in, by sandbox: the id of
	// each. Whichever is over gets a MoveSettle. SandboxIDs has those as well.
	Moves map[string]string `json:"moves,omitempty"`
}

// NodeUsage is how much the sandboxes of a node used.
type NodeUsage struct {
	// Source names the count: another one of the same node begins at zero.
	Source string       `json:"source"`
	Totals []UsageTotal `json:"totals"`
}

// UsageTotal is how much a sandbox used within an hour in one size, so far.
type UsageTotal struct {
	SandboxID      string    `json:"sandbox_id"`
	Hour           time.Time `json:"hour"` // its beginning
	VCPUs          int       `json:"vcpus"`
	MemoryMiB      int       `json:"memory_mib"`
	ActiveMs       int64     `json:"active_ms"`
	EgressBytesIn  int64     `json:"egress_bytes_in"`
	EgressBytesOut int64     `json:"egress_bytes_out"`
}

// HeldSandboxes is the node's answer to GET /internal/v1/held.
type HeldSandboxes struct {
	SandboxIDs *[]string `json:"sandbox_ids"`
	// Ended are sandboxes the node no longer holds because they ended by
	// themselves, with the reason. An older node leaves it out.
	Ended map[string]string `json:"ended,omitempty"`
	// States: see HeartbeatRequest.
	States map[string]string `json:"states,omitempty"`
}

// HeartbeatResponse is returned (200) when the heartbeat carries a new node
// token during rotation or took the usage; a plain heartbeat answers 204 with no
// body.
type HeartbeatResponse struct {
	NodeToken string `json:"node_token,omitempty"`
	// UsageTaken: all of HeartbeatRequest.Usage is in the store.
	UsageTaken bool `json:"usage_taken,omitempty"`
	// SleepAll is the id of the wish that all sandboxes of the node sleep, for a
	// reboot of its machine. "" ends it. Nil: this gateway doesn't know.
	SleepAll *string `json:"sleep_all,omitempty"`
}

// Error is the JSON error body of nodes and guest-agents. The gateway adds to it,
// see ErrorDetail.
type Error struct {
	Error string `json:"error"`
	// Code tells apart failures that share a status, for programs.
	Code string `json:"code,omitempty"`
	// URL is that of a StartsBlocked, whose code and message are above then.
	URL string `json:"url,omitempty"`
	// Blocked: the error is a StartsBlocked. Only from a node to the gateway.
	Blocked bool `json:"starts_blocked,omitempty"`
}

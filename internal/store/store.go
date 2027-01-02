// Package store is the gateway's control-plane state: API keys, nodes,
// templates, sandboxes and usage events. Production uses Postgres with the
// schema in schema.sql; dev and single-VPS installs use the in-memory store
// (optionally persisted to a JSON file).
package store

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("store: not found")

// ErrConflict is returned when a row already exists.
var ErrConflict = errors.New("store: already exists")

// PostgresSchema is the reference schema for the 5 control-plane tables.
//
//go:embed schema.sql
var PostgresSchema string

// APIKey authenticates public API calls. Only the SHA-256 of the key is kept.
type APIKey struct {
	ID        string     `json:"id"`
	OwnerID   string     `json:"owner_id"`
	Name      string     `json:"name"`
	Hash      string     `json:"hash"`
	Prefix    string     `json:"prefix"` // first chars, for display
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// Policy is the JSON of the limits the key works under (proto.KeyPolicy);
	// empty for a key without any.
	Policy string `json:"policy,omitempty"`
	// SandboxID binds the key to the MCP endpoint of one sandbox; empty for an
	// ordinary key.
	SandboxID string `json:"sandbox_id,omitempty"`
	// ParentID is the key a bound key was made with and acts for; it opens
	// nothing once that one is revoked.
	ParentID string `json:"parent_id,omitempty"`
	// LastUsedAt is nil when that is not known. LastClient is the
	// proto.ClientInfo of that request, as JSON, or empty.
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	LastClient string     `json:"last_client,omitempty"`
	// Owner is what was decided about the owner, or nil. Only LookupAPIKey
	// fills it in.
	Owner *Owner `json:"-"`
}

// Node is a worker (safepitd) known to the gateway.
type Node struct {
	ID string `json:"id"`
	// OwnerID is whose node it is: only sandboxes of that owner go there. It is
	// empty for a node that is there for every owner. It never changes, see
	// own_nodes.go.
	OwnerID   string `json:"owner_id,omitempty"`
	URL       string `json:"url"`
	Runtime   string `json:"runtime"`
	Capacity  int    `json:"capacity"`
	TokenHash string `json:"token_hash"`
	Token     string `json:"-"` // kept in memory only, presented to the node
	// TokenEnc is the node token encrypted at rest (AES-256-GCM under a key
	// derived from the cluster secret), set in HA so other replicas can call
	// the node. Empty without HA.
	TokenEnc string `json:"-"`
	// TokenIssuedAt is when the current token was issued; older than
	// --node-token-ttl the next heartbeat carries a new token.
	TokenIssuedAt time.Time `json:"token_issued_at,omitempty"`
	// PendingTokenHash/PendingTokenEnc hold the new token during rotation
	// until the gateway first sees it used; the current token stays valid
	// meanwhile.
	PendingTokenHash     string    `json:"pending_token_hash,omitempty"`
	PendingTokenEnc      string    `json:"-"`
	PendingTokenIssuedAt time.Time `json:"pending_token_issued_at,omitempty"`
	// TokenRotate forces a rotation at the node's next heartbeat (`sp node rotate`).
	TokenRotate bool   `json:"token_rotate,omitempty"`
	State       string `json:"state"` // ready | draining | closed | offline | revoked
	Sandboxes   int    `json:"sandboxes"`
	Version     string `json:"version"`
	CPUTemplate string `json:"cpu_template,omitempty"` // snapshots restore only on equal templates
	// Cordoned: it gets no new sandboxes. Only SetNodeCordoned changes it.
	Cordoned bool `json:"cordoned,omitempty"`
	// Features is what the node says it can do (proto.NodeFeature*), separated by
	// commas. One from before they were asked for has none.
	Features string `json:"features,omitempty"`
	// Resources is the JSON of the proto.NodeResources that it said last, "" when
	// it doesn't say.
	Resources string `json:"resources,omitempty"`
	// Labels are those that the node joined with, until SetNodeLabels.
	Labels proto.NodeLabels `json:"labels"`
	// Built is the date of its version in RFC 3339, "" when it doesn't say.
	Built string `json:"built,omitempty"`
	// Sleep is there while all of its sandboxes are to sleep: what the gateway
	// keeps of that. Only SwapNodeSleep changes it.
	Sleep string `json:"sleep,omitempty"`
	// SnapshotsShared reports a shared SnapshotStore (S3): cross-node
	// forks/restores can read snapshots on any node using it.
	SnapshotsShared bool      `json:"snapshots_shared,omitempty"`
	LastHeartbeat   time.Time `json:"last_heartbeat"`
	CreatedAt       time.Time `json:"created_at"`
}

// slept returns the new state of a live sandbox that the node of its record says
// is in state now, "" when nothing about its room changes. One that is being
// made, or moves, is up to who does that.
func (s Sandbox) slept(state string) string {
	const asleep = "hibernated"
	runs := func(st string) bool { return st == "running" || st == "paused" }
	if s.DeletedAt == nil && s.MoveID == "" && (s.State == asleep && runs(state) || runs(s.State) && state == asleep) {
		return state
	}
	return ""
}

// NodeLoad is what the records say is on a node.
type NodeLoad struct {
	Sandboxes int
	// Taken is what those take that run or are paused: one that hibernates takes
	// nothing.
	Taken proto.Room
	// Starting and StartingRoom are the part of those that are being created. Their
	// node may still refuse them.
	Starting     int
	StartingRoom proto.Room
	// Egress is what EgressByNode says. LoadByNode leaves it 0.
	Egress int64
}

// Has is what the node says that it has, false when it doesn't say. What an
// older version of it or of the gateway left in the record doesn't count.
func (n Node) Has() (r proto.NodeResources, says bool) {
	if n.Resources == "" || !slices.Contains(strings.Split(n.Features, ","), proto.NodeFeatureResources) {
		return r, false
	}
	return r, json.Unmarshal([]byte(n.Resources), &r) == nil
}

// Template is a base image a sandbox boots from (rootfs + kernel + optional
// pre-warmed snapshot).
type Template struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	RootfsKey   string    `json:"rootfs_key"`
	KernelKey   string    `json:"kernel_key"`
	SnapshotKey string    `json:"snapshot_key,omitempty"`
	VCPUs       int       `json:"vcpus"`
	MemoryMiB   int       `json:"memory_mib"`
	CreatedAt   time.Time `json:"created_at"`
}

// Sandbox is the control-plane record of a sandbox.
type Sandbox struct {
	ID          string `json:"id"`
	OwnerID     string `json:"owner_id"`
	TemplateID  string `json:"template_id"`
	NodeID      string `json:"node_id"`
	Runtime     string `json:"runtime"`
	State       string `json:"state"`
	StateReason string `json:"state_reason,omitempty"` // set by MarkSandboxLost only; "" = unknown
	// AgentAuth names the auth profiles whose sessions it was given, separated
	// by commas. Set once, when it is made.
	AgentAuth   string            `json:"agent_auth,omitempty"`
	SnapshotKey string            `json:"snapshot_key,omitempty"`
	ParentID    string            `json:"parent_id,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	// ExpiresAt is set when the create request had timeout_sec; the gateway
	// reaper destroys the sandbox after it.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// PreviewAuth is "public" (default) or "token": token previews require
	// ?safepit_token=<HMAC> on first visit, then set a host cookie.
	PreviewAuth string `json:"preview_auth,omitempty"`
	// APIKeyID is the key that created the sandbox. Like the three fields
	// below it is set at creation, and UpdateSandbox leaves it alone.
	APIKeyID string `json:"api_key_id,omitempty"`
	// EgressPolicy is the JSON of the policy in force, with the credential
	// values sealed; only SetSandboxEgress changes it. Empty when unknown: the
	// sandbox is from before policies were stored.
	EgressPolicy string `json:"egress_policy,omitempty"`
	// IdlePauseSec and IdleDeleteSec are how long the sandbox may stay idle
	// before it is paused, and then destroyed; 0 leaves it to the node, and to
	// nobody.
	IdlePauseSec  int `json:"idle_pause_sec,omitempty"`
	IdleDeleteSec int `json:"idle_delete_sec,omitempty"`
	// DesktopLinkGen is part of every link to the desktop: a link made before
	// the last RevokeDesktopLinks opens nothing. Only that changes it.
	DesktopLinkGen int64 `json:"desktop_link_gen,omitempty"`
	// The size it has, 0 in one from before sizes were kept. SetSandboxSize
	// changes it.
	VCPUs     int `json:"vcpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
	DiskMiB   int `json:"disk_mib,omitempty"`
	// StoredBytes is what it takes while it hibernates. SetStoredBytes changes it.
	StoredBytes int64 `json:"stored_bytes,omitempty"`
	// FromSnapshot is the id of the named snapshot that it was made of, which
	// may be gone. Set once.
	FromSnapshot string `json:"from_snapshot,omitempty"`
	// Suspended says that its node was told of the suspension of the owner:
	// one of the Suspended* marks. MarkSuspended changes it, and UpdateSandbox
	// clears it when the sandbox moves to another node.
	Suspended string `json:"suspended,omitempty"`
	// GuardDue says that its node may not know what the owner may do now.
	// SetOwner sets it, MarkGuarded clears it, and UpdateSandbox sets it when the
	// sandbox moves to another node.
	GuardDue bool `json:"guard_due,omitempty"`
	// OwnerSuspendedAt is there while the owner is suspended. The store fills
	// it in.
	OwnerSuspendedAt *time.Time `json:"-"`
	// ToldState is the state after the last Event of this sandbox, and ToldAt
	// the cursor of that one. Only what adds events changes them.
	ToldState string `json:"told_state,omitempty"`
	ToldAt    int64  `json:"told_at,omitempty"`
	// Uses, only for one that is being made, are the secrets in EgressPolicy, and
	// SecretState says whether it has them as they are now (secret_uses.go).
	Uses        []SecretUse `json:"-"`
	SecretState int         `json:"secret_state,omitempty"`
	// Name is what its owner calls it, "" = nothing.
	Name string `json:"name,omitempty"`
	// Run is the JSON of how the command that it was made for goes, "" without
	// one. SetSandboxRun changes it. EndReason is EndExited while ExpiresAt is
	// there because the command has ended.
	Run       string `json:"run,omitempty"`
	EndReason string `json:"end_reason,omitempty"`
	// MoveID is the move to the node MoveTo that is under way, "" when there is
	// none, and Moves how often it has moved. Only MoveStore changes them.
	MoveID string `json:"move_id,omitempty"`
	MoveTo string `json:"move_to,omitempty"`
	Moves  int    `json:"moves,omitempty"`
	// Sleep is the record in the shared bucket that another node may wake it from
	// when its own is lost, "" when there is none. SleepN counts what the node said
	// about it. Only SleepStore changes them.
	Sleep  string `json:"sleep,omitempty"`
	SleepN int64  `json:"sleep_n,omitempty"`
	// Queue is the place of one that waits to be started; it is not a sandbox of
	// the store yet (QueuedSandbox).
	Queue     *QueuePlace `json:"-"`
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`
	DeletedAt *time.Time  `json:"deleted_at,omitempty"`
}

// SandboxPage asks for a part of an owner's sandboxes.
type SandboxPage struct {
	OwnerID  string
	APIKeyID string // only those created with this key; "" = any
	// Metadata is what they have in theirs, each key with its value.
	Metadata map[string]string
	// After is the last sandbox of the page before; the zero value starts at
	// the beginning. That sandbox may be gone meanwhile.
	After SandboxCursor
	Limit int
}

// SandboxChange is what ChangeSandbox writes.
type SandboxChange struct {
	Name *string
	// Expires: ExpiresAt is written, nil for never.
	Expires   bool
	ExpiresAt *time.Time
	// IdlePauseSec, which its node then has to be told.
	IdlePauseSec *int
}

// SandboxCursor is the place of a sandbox in the order of ListSandboxes.
type SandboxCursor struct {
	CreatedAt time.Time
	ID        string
}

// UsageEvent is one billable/auditable event.
type UsageEvent struct {
	ID        int64     `json:"id"`
	SandboxID string    `json:"sandbox_id"`
	OwnerID   string    `json:"owner_id"`
	Kind      string    `json:"kind"` // create, exec, pause, resume, fork, rebuild, destroy, cpu_ms, egress_bytes
	Quantity  int64     `json:"quantity"`
	At        time.Time `json:"at"`
}

// Store is the control-plane persistence interface.
type Store interface {
	CreateAPIKey(ctx context.Context, k APIKey) error
	// LookupAPIKey finds a key that is not revoked by its hash.
	LookupAPIKey(ctx context.Context, hash string) (APIKey, error)
	// GetAPIKey and ListAPIKeys return revoked keys too.
	GetAPIKey(ctx context.Context, id string) (APIKey, error)
	ListAPIKeys(ctx context.Context) ([]APIKey, error)
	// RevokeAPIKey marks id revoked at the given time (the first one stays);
	// ErrNotFound if the id does not exist.
	RevokeAPIKey(ctx context.Context, id string, at time.Time) error
	// SetAPIKeyPolicy replaces the policy of a key; ErrNotFound if the id does
	// not exist.
	SetAPIKeyPolicy(ctx context.Context, id, policy string) error

	// PutSecret adds a secret, or replaces the one with the same owner and
	// name. It is dated UpdatedAt (zero = now); a replaced one keeps the
	// CreatedAt it had.
	PutSecret(ctx context.Context, sec Secret) error
	// WriteSecret is PutSecret, only over the version want (0 = only if there is
	// none, nil = whatever it is). ErrConflict: it isn't that. It returns the
	// secret as it was written, with its new Version.
	WriteSecret(ctx context.Context, sec Secret, want *int64) (Secret, error)
	// ListSecrets returns the secrets of an owner ("" = of all), by owner and
	// name.
	ListSecrets(ctx context.Context, ownerID string) ([]Secret, error)
	// DeleteSecret returns ErrNotFound if the owner has none of that name.
	DeleteSecret(ctx context.Context, ownerID, name string) error

	// PutAuthProfile makes or replaces the owner's profile for p.Agent. What
	// had it leased loses the lease: the new session is not the one it holds.
	PutAuthProfile(ctx context.Context, p AuthProfile) error
	GetAuthProfile(ctx context.Context, ownerID, agent string) (AuthProfile, error)
	// ListAuthProfiles returns the owner's, without their Blob.
	ListAuthProfiles(ctx context.Context, ownerID string) ([]AuthProfile, error)
	// DeleteAuthProfile returns ErrConflict while a live sandbox leases it,
	// unless force is set.
	DeleteAuthProfile(ctx context.Context, ownerID, agent string, force bool) error
	// AcquireAuthLease gives the profile to one sandbox, whose row must exist
	// by then. ErrConflict means that another live sandbox has it; a lease of
	// one that is deleted or lost counts for nothing.
	AcquireAuthLease(ctx context.Context, ownerID, agent, sandboxID string) error
	// ReplaceAuthBlob changes the Blob from old to blob, as of at.
	// ErrConflict: it is not old any more. The lease stays: it ends with its
	// sandbox.
	ReplaceAuthBlob(ctx context.Context, ownerID, agent, old, blob string, at time.Time) error

	// CreateSnapshot returns ErrConflict when the owner has one of that name,
	// ErrTooManySnapshots when they have limit of them (0 = no limit), a
	// *LimitError when they are at the limit of their storage, and a
	// *SuspendedError.
	CreateSnapshot(ctx context.Context, sn Snapshot, limit int, evs ...Event) error
	// GetSnapshot finds the owner's by its id or its name.
	GetSnapshot(ctx context.Context, ownerID, ref string) (Snapshot, error)
	// ListSnapshots returns an owner's ("" = of all), the oldest first.
	ListSnapshots(ctx context.Context, ownerID string) ([]Snapshot, error)
	// FinishSnapshot writes the state, the error, the sizes, the config and
	// where it can be used (Shared, CPUTemplate) of one that is being created.
	// ErrNotFound: it is not, any more. A *LimitError: with it the owner would be
	// over a limit, so it is written down as failed, for that reason. evs make
	// the events of the snapshot as it was written.
	FinishSnapshot(ctx context.Context, sn Snapshot, evs ...func(Snapshot) Event) error
	DeleteSnapshot(ctx context.Context, id string, evs ...Event) error

	UpsertNode(ctx context.Context, n Node) error
	GetNode(ctx context.Context, id string) (Node, error)
	ListNodes(ctx context.Context) ([]Node, error)

	UpsertTemplate(ctx context.Context, t Template) error
	GetTemplate(ctx context.Context, id string) (Template, error)
	ListTemplates(ctx context.Context) ([]Template, error)

	CreateSandbox(ctx context.Context, s Sandbox) error
	GetSandbox(ctx context.Context, id string) (Sandbox, error)
	// GetSandboxes is GetSandbox for many: those that are not found are left out.
	GetSandboxes(ctx context.Context, ids []string) ([]Sandbox, error)
	// UpdateSandbox writes s, except for what another method changes (ExpiresAt,
	// EgressPolicy, the size and so on) or nothing does (APIKeyID, AgentAuth):
	// callers write back a record they read earlier, which must not undo what was
	// set meanwhile. After a move, also NodeID and State of an earlier record are
	// not written.
	UpdateSandbox(ctx context.Context, s Sandbox, evs ...Event) error
	// ChangeSandbox writes what c has of a live sandbox. ErrNotFound for one in
	// the state "error", and for a new end when the old one has passed: both
	// are about to be deleted.
	ChangeSandbox(ctx context.Context, id string, c SandboxChange) error
	// SetSandboxRun changes Run of a live sandbox. ErrNotFound also when it isn't
	// c.From any more: somebody else was first.
	SetSandboxRun(ctx context.Context, id string, c RunChange) error
	// SetSandboxEgress replaces the stored egress policy of a live sandbox, and
	// the secrets that it uses.
	SetSandboxEgress(ctx context.Context, id, policy string, uses ...SecretUse) error
	SecretUseStore
	AgentAccountStore
	// RevokeDesktopLinks adds one to the DesktopLinkGen of a live sandbox.
	RevokeDesktopLinks(ctx context.Context, id string) error
	// ListSandboxes returns the live sandboxes of an owner ("" = of all), the
	// oldest first. It reads them whole: what runs for every request or
	// heartbeat uses one of the four below.
	ListSandboxes(ctx context.Context, ownerID string) ([]Sandbox, error)
	// ListSandboxPage returns the first q.Limit of the live sandboxes that q
	// asks for, in the order of ListSandboxes.
	ListSandboxPage(ctx context.Context, q SandboxPage) ([]Sandbox, error)
	// ListNodeSandboxes returns the live sandboxes recorded on a node, in no
	// order.
	ListNodeSandboxes(ctx context.Context, nodeID string) ([]Sandbox, error)
	// NoteStates records which sandboxes of a node went to sleep, or woke, by
	// themselves. states has those of some of them. What doesn't change
	// whether a sandbox takes room is left as it is: a client who asks gets
	// the state from the node.
	NoteStates(ctx context.Context, nodeID string, states map[string]string) error
	// LoadByNode is what is on each node that has a live sandbox, without those
	// in the state "lost". One that moves counts on both. It runs for every
	// create.
	LoadByNode(ctx context.Context) (map[string]NodeLoad, error)
	// EgressByNode is how many bytes a second the running sandboxes of each node
	// may send together, where their owner has a limit for that.
	EgressByNode(ctx context.Context) (map[string]int64, error)
	// CountKeySandboxes counts the live sandboxes of an owner that were made
	// with one key, without those in the state "lost".
	CountKeySandboxes(ctx context.Context, ownerID, keyID string) (int, error)
	// DeleteSandbox marks a sandbox as gone, and drops the keys bound to it.
	DeleteSandbox(ctx context.Context, id string, evs ...Event) error
	// MarkSandboxLost moves a running, paused or hibernated sandbox to the
	// state "lost" and reports whether it did. Any other sandbox, a missing
	// one included, stays as it is. reason is why, "" when nobody knows.
	MarkSandboxLost(ctx context.Context, id, reason string, evs ...Event) (bool, error)

	AppendUsage(ctx context.Context, e UsageEvent) error
	// AppendUsageAgain is AppendUsage of an event whose first time failed, which
	// may still have stored it. It is told by its At.
	AppendUsageAgain(ctx context.Context, e UsageEvent) error
	ListUsage(ctx context.Context, sandboxID string) ([]UsageEvent, error)

	WebhookStore
	IdempotencyStore
	AccessRequestStore
	AdminStore
	OwnerStore
	UsageStore
	EventStore
	QueueStore
	MoveStore
	SnapshotKeyStore
	LeftoverStore
	SleepStore
	BrowserTokenStore
	KeyActivityStore
	GuardStore

	Close() error
}

// HashKey returns the stored form of an API key or node token.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

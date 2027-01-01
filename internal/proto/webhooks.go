package proto

import (
	"encoding/json"
	"time"
)

// The types of events a webhook gets.
const (
	EventSandboxCreated = "sandbox.created"
	EventSandboxStarted = "sandbox.started"
	EventSandboxPaused  = "sandbox.paused"
	EventSandboxStopped = "sandbox.stopped" // hibernated: on disk, no memory
	EventSandboxError   = "sandbox.error"
	EventSandboxDeleted = "sandbox.deleted"
	EventSandboxLost    = "sandbox.lost"
	EventSandboxExited  = "sandbox.exited"
	// EventSandboxCPULimited: it has fewer vCPUs. EventSandboxCPURestored: it has
	// its own again.
	EventSandboxCPULimited  = "sandbox.cpu_limited"
	EventSandboxCPURestored = "sandbox.cpu_restored"
	// EventSandboxResized: it has another size, by a request or because it was
	// larger only for a while.
	EventSandboxResized = "sandbox.resized"
	// EventSnapshotCreated: it is being made. EventSnapshotReady says when it can
	// be used.
	EventSnapshotCreated = "snapshot.created"
	EventSnapshotReady   = "snapshot.ready"
	EventSnapshotFailed  = "snapshot.failed"
	EventSnapshotDeleted = "snapshot.deleted"
	// EventSandboxQueued: it waits for a free place. EventSandboxQueueEnded: it
	// does not any more.
	EventSandboxQueued     = "sandbox.queued"
	EventSandboxQueueEnded = "sandbox.queue_ended"
	EventWebhookTest       = "webhook.test"
)

// WebhookEvents are the types a webhook can choose from. EventWebhookTest is
// sent only by hand.
var WebhookEvents = []string{
	EventSandboxCreated, EventSandboxStarted, EventSandboxPaused, EventSandboxStopped,
	EventSandboxError, EventSandboxDeleted, EventSandboxLost, EventSandboxExited, EventSandboxQueued, EventSandboxQueueEnded,
	EventSandboxCPULimited, EventSandboxCPURestored, EventSandboxResized,
	EventSnapshotCreated, EventSnapshotReady, EventSnapshotFailed, EventSnapshotDeleted,
}

// Webhook is what the API returns for one. The secret is there only in the
// answers of the create and the rotation.
type Webhook struct {
	ID          string   `json:"id"`
	URL         string   `json:"url"`
	Events      []string `json:"events"` // empty = all
	Description string   `json:"description,omitempty"`
	Disabled    bool     `json:"disabled"`
	Secret      string   `json:"secret,omitempty"`
	// PreviousSecretExpiresAt is until when what is sent is also signed with
	// the secret from before the last rotation.
	PreviousSecretExpiresAt *time.Time `json:"previous_secret_expires_at,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
}

// CreateWebhookRequest is the body of POST /v1/webhooks.
type CreateWebhookRequest struct {
	URL         string   `json:"url"`
	Events      []string `json:"events,omitempty"`
	Description string   `json:"description,omitempty"`
	Disabled    bool     `json:"disabled,omitempty"`
}

// UpdateWebhookRequest is the body of PATCH /v1/webhooks/{id}; what is missing
// stays.
type UpdateWebhookRequest struct {
	URL         *string   `json:"url,omitempty"`
	Events      *[]string `json:"events,omitempty"`
	Description *string   `json:"description,omitempty"`
	Disabled    *bool     `json:"disabled,omitempty"`
}

// WebhookDelivery is one event on its way to one webhook, or there.
type WebhookDelivery struct {
	ID        string `json:"id"`
	EventID   string `json:"event_id"` // the webhook-id header
	Type      string `json:"type"`
	SandboxID string `json:"sandbox_id,omitempty"`
	State     string `json:"state"` // pending, delivered or failed
	Attempts  int    `json:"attempts"`
	// Status and Error are of the last attempt.
	Status        int             `json:"status,omitempty"`
	Error         string          `json:"error,omitempty"`
	NextAttemptAt *time.Time      `json:"next_attempt_at,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	DoneAt        *time.Time      `json:"done_at,omitempty"`
	Payload       json.RawMessage `json:"payload"`
}

// Event is the body of a webhook request.
type Event struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      EventData `json:"data"`
}

// EventData says which sandbox or snapshot an event is about.
type EventData struct {
	SandboxID string            `json:"sandbox_id,omitempty"`
	Template  string            `json:"template,omitempty"`
	ParentID  string            `json:"parent_id,omitempty"` // of a fork
	State     string            `json:"state,omitempty"`     // after the event
	Reason    string            `json:"reason,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	WebhookID string            `json:"webhook_id,omitempty"` // of a test
	Snapshot  *Snapshot         `json:"snapshot,omitempty" doc:"In snapshot.*"`
	Run       *SandboxRun       `json:"run,omitempty" doc:"In sandbox.exited: how the command ended"`
	CPULimit  *CPULimit         `json:"cpu_limit,omitempty" doc:"In sandbox.cpu_limited: the one that holds. In sandbox.cpu_restored: the one that has ended"`
	Size      *Size             `json:"size,omitempty" doc:"In sandbox.resized: what it has now"`
}

// NodeEvent is something that a node did to a sandbox, or saw happen to it.
type NodeEvent struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandbox_id"`
	Type      string    `json:"type"`
	Reason    string    `json:"reason,omitempty"`
	At        time.Time `json:"at"`
	// Actor is the HeaderActor of the request that did it.
	Actor string `json:"actor,omitempty"`
	// Run is with EventSandboxExited.
	Run *SandboxRun `json:"run,omitempty"`
	// CPULimit is with EventSandboxCPULimited and EventSandboxCPURestored.
	CPULimit *CPULimit `json:"cpu_limit,omitempty"`
	// Size is with EventSandboxResized.
	Size *Size `json:"size,omitempty"`
	// ConstantUse: the sandbox itself used all it had for too long, so its owner
	// gets CPULimit.
	ConstantUse bool `json:"constant_use,omitempty"`
}

// NodeEvents is POST /internal/v1/nodes/{id}/events, in the order in which they
// happened. The same event may come twice, with the same ID.
type NodeEvents struct {
	Events []NodeEvent `json:"events"`
}

// MaxNodeEvents is how many events one request may have.
const MaxNodeEvents = 200

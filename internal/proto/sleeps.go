package proto

import "time"

// A sleeping sandbox outlives its node (docs/design/SEALED-SNAPSHOTS.md, "What M3
// adds"). Its node keeps the record of it in the shared bucket, and has the gateway
// write down which record counts. When the node is lost another one takes it.

// SleepsRequest is POST /internal/v1/nodes/{id}/sleeps on the gateway, by sandbox.
type SleepsRequest struct {
	Sandboxes map[string]SleepReport `json:"sandboxes"`
}

// SleepReport says how a sandbox of the node sleeps. Before its guest runs again
// the node says "", and waits for the answer.
type SleepReport struct {
	Sleep string `json:"sleep"` // the id of the record, "" = none may be taken
	// N orders what a node says of a sandbox: a lower one came late.
	N int64 `json:"n"`
}

// SleepsAnswer names the sandboxes for which nothing was written, and why.
type SleepsAnswer struct {
	Behind  map[string]int64 `json:"behind,omitempty"`  // the N that is there
	Moving  []string         `json:"moving,omitempty"`  // ask again
	Foreign []string         `json:"foreign,omitempty"` // of another node
	Gone    []string         `json:"gone,omitempty"`    // deleted
}

// MaxSleeps is how many sandboxes one request may be about.
const MaxSleeps = 100

// MoveTake is the step "take" of a move, for nodes with NodeFeatureSleeps: B takes a
// sandbox whose node is lost from the bucket. As after "in", nobody may use it
// before MoveSettle.
type MoveTake struct {
	MoveID string `json:"move_id"`
	Sleep  string `json:"sleep"` // what the row says
	N      int64  `json:"n"`
	// Unreported takes a later record too, which the row doesn't know of.
	Unreported bool `json:"unreported,omitempty"`
}

// Why a sandbox can't be taken from the bucket: codes of 409 answers to take. They
// are about the sandbox, so no other node could take it either.
const (
	// CodeSleepUnreported: the bucket has a later record than the row says.
	CodeSleepUnreported = "sleep_unreported"
	// CodeSleepMissing: the bucket has no record that may be taken.
	CodeSleepMissing = "sleep_missing"
)

// MoveTaken is the record that B took.
type MoveTaken struct {
	SleptAt time.Time `json:"slept_at"`
}

// MoveForget is the step "forget": the sandbox is not this node's any more, whatever
// it does there. The node drops it, and deletes nothing from the shared store.
type MoveForget struct {
	To string `json:"to,omitempty"` // the node that has it, if any
}

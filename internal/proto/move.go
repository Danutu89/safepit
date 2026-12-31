package proto

import "encoding/json"

// A sandbox moves from node A to node B (docs/design/MOVING.md). The gateway
// drives it with calls to /internal/v1/sandboxes/{id}/move/<step>, all POST with
// JSON, for nodes with NodeFeatureMove. Each may be repeated with the same
// MoveID and then answers the same.
//
//	ask      A  MoveAsk      MoveOffer
//	reserve  B  MoveReserve  {}
//	out      A  MoveOut      MoveBundle
//	in       B  MoveIn       {}
//	settle   A and B  MoveSettle  MoveSettled
//
// Until the store says that the sandbox is on B, it is A's.

// CodeMoving: the sandbox is moving to another node, or has. The gateway sends
// the request there; nothing of it was done here. A node says it with 503.
const CodeMoving = "moving"

// HeaderMoving is "1" on an answer with CodeMoving that is the node's own. A
// node takes it out of what a guest answers, which may have the same status and
// body: the gateway goes by the header, never by the body.
const HeaderMoving = "X-Safepit-Moving"

// Why a move can't be: codes of 409 answers to ask, reserve and out.
const (
	// CodeMoveBusy: something is open (MoveOffer.Open). It may work later, or
	// with Force.
	CodeMoveBusy = "move_busy"
	// CodeMoveUnable: this sandbox can't leave A, or not to this B. The error
	// says why; another B may do.
	CodeMoveUnable = "move_unable"
	// CodeMoveFull: B has no room for it now.
	CodeMoveFull = "move_full"
)

type MoveAsk struct {
	MoveID string `json:"move_id"`
}

// MoveOffer is what A says of the sandbox.
type MoveOffer struct {
	State string `json:"state"` // running, paused or hibernated
	// Open is what a move without Force waits for, by kind (Node.Open).
	Open map[string]int `json:"open,omitempty"`
	// Needs is for B to check. The gateway passes it on unread.
	Needs json.RawMessage `json:"needs"`
}

type MoveReserve struct {
	MoveID string          `json:"move_id"`
	Needs  json.RawMessage `json:"needs"`
	// Wake: the sandbox sleeps and moves because it has no room to wake. B holds
	// what it needs to run, also for a while after it arrived.
	Wake bool `json:"wake,omitempty"`
}

// MoveOut has A hibernate the sandbox and give it out. Without Force it answers
// CodeMoveBusy when something is open, and everything is as before.
type MoveOut struct {
	MoveID string `json:"move_id"`
	To     string `json:"to"` // the id of B
	// Key seals the bundle: random, for this one try, and neither stored nor
	// logged.
	Key   []byte `json:"key"`
	Force bool   `json:"force,omitempty"`
}

type MoveBundle struct {
	// State is the one that it had: B restores it.
	State  string `json:"state"`
	Sealed []byte `json:"sealed"`
}

// MoveIn has B take the bundle. The sandbox is there, but nobody may use it
// before MoveSettle with Yours.
type MoveIn struct {
	MoveID string `json:"move_id"`
	Key    []byte `json:"key"`
	State  string `json:"state"`
	Sealed []byte `json:"sealed"`
}

// MoveSettle ends a move, also one that was given up, and also for a node that
// knows nothing of it. Yours: the sandbox is this node's, which gives it back
// its state. Else the node forgets it, and deletes nothing from the shared store.
type MoveSettle struct {
	MoveID string `json:"move_id"`
	Yours  bool   `json:"yours"`
}

type MoveSettled struct {
	// State is that of the sandbox now, "" when it is not here. Error says why it
	// is not the one that it had: it stays hibernated, and the next use wakes it.
	State string `json:"state,omitempty"`
	Error string `json:"error,omitempty"`
}

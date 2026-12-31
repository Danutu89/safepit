package proto

import "time"

// MoveSandboxRequest is the body of POST /admin/v1/sandboxes/{id}/move.
type MoveSandboxRequest struct {
	To string `json:"to,omitempty" doc:"The node to move it to. Default: the one with the most room"`
	DrainNodeRequest
}

// DrainNodeRequest is the body of POST /admin/v1/nodes/{node}/drain.
type DrainNodeRequest struct {
	TimeoutSec int  `json:"timeout_sec,omitempty" doc:"How long to try a sandbox that is in use, or that finds no room. Default: 600"`
	Force      bool `json:"force,omitempty" doc:"Also a sandbox with commands, terminals or connections open: they are cut"`
	Check      bool `json:"check,omitempty" doc:"Move nothing, only say what could move"`
}

// SandboxMove is what was asked for, and how it went.
type SandboxMove struct {
	SandboxID string    `json:"sandbox_id"`
	From      string    `json:"from"`
	To        string    `json:"to,omitempty" doc:"Once it is done, the node that it went to"`
	State     string    `json:"state" enum:"waiting,done,failed,checked,lost" doc:"checked: it could move. lost: it ran on a node that is lost, and is lost with it"`
	Note      string    `json:"note,omitempty" doc:"Why it waits or failed"`
	Force     bool      `json:"force,omitempty"`
	Check     bool      `json:"check,omitempty"`
	NodeLost  bool      `json:"node_lost,omitempty" doc:"Asked for because the node is lost"`
	Until     time.Time `json:"until" doc:"When a sandbox that is in use, or that finds no room, is given up"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// NodeDrain is how far a node is from empty.
type NodeDrain struct {
	Node AdminNode `json:"node"`
	// Empty: its host can go away.
	Empty bool          `json:"empty" doc:"No sandbox is on it: its host can go away"`
	Moves []SandboxMove `json:"moves" doc:"Of the last drain, for a day"`
}

// LoseNodeRequest is the body of POST /admin/v1/nodes/{node}/lost.
type LoseNodeRequest struct {
	// Confirm keeps a script or a slip from giving up a node that lives.
	Confirm          string `json:"confirm" doc:"The id of the node, once more"`
	AcceptUnreported bool   `json:"accept_unreported,omitempty" doc:"Also take sandboxes whose last sleep the node could not report"`
	TimeoutSec       int    `json:"timeout_sec,omitempty" doc:"How long to look for room on other nodes. Default: 600"`
}

// LostNode is how it went with the sandboxes of a node that was given up.
type LostNode struct {
	Node  AdminNode     `json:"node"`
	Moves []SandboxMove `json:"moves" doc:"Of the last request, for a day"`
}

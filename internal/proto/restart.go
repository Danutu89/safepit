package proto

import "time"

// What a node does with a sandbox whose machine is gone: after a restart of the
// server, a crash of the node, or an end of the VM by itself.
const (
	RestartNo = "no" // it is lost, as without a policy
	// RestartAlways: it boots again on its own disk. Its memory is lost.
	RestartAlways = "always"
)

// StateRestarting is a sandbox with RestartAlways that does not run now and that
// its node starts again.
const StateRestarting = "restarting"

// NodeFeatureRestart: NodeCreateRequest.RestartPolicy and PUT
// /internal/v1/sandboxes/{id}/restart-policy. A node says it only when its
// runtime can.
const NodeFeatureRestart = "restart_policy"

const (
	// CodeNotSupported: the runtime of the sandbox can't do this.
	CodeNotSupported = "not_supported"
	// CodeSandboxRestarting: it does not run now and starts again by itself.
	CodeSandboxRestarting = "sandbox_restarting"
)

// The events of a sandbox with RestartAlways.
const (
	// EventSandboxRestarting: it ended, or a try to start it again failed. The
	// reason says why. Another try follows.
	EventSandboxRestarting = "sandbox.restarting"
	// EventSandboxRestarted: it runs again, on its disk and without the memory
	// of before. The reason says why it had ended.
	EventSandboxRestarted = "sandbox.restarted"
)

// RestartStatus is what a sandbox with RestartAlways tells about that. Only its
// node knows it.
type RestartStatus struct {
	RestartPolicy string     `json:"restart_policy,omitempty" doc:"always, or not there. Lists don't tell"`
	Restarts      *int       `json:"restarts,omitempty" doc:"How often it was started again, failures included"`
	RestartReason string     `json:"restart_reason,omitempty" doc:"Why the last time"`
	RestartedAt   *time.Time `json:"restarted_at,omitempty"`
}

// NodeRestartPolicy is the body of PUT
// /internal/v1/sandboxes/{id}/restart-policy on a node.
type NodeRestartPolicy struct {
	RestartPolicy string `json:"restart_policy"`
}

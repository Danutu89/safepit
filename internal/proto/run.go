package proto

import "time"

// RunRequest is the command that a sandbox is made for (CreateSandboxRequest.Run).
type RunRequest struct {
	Cmd       []string          `json:"cmd,omitempty" doc:"The program and its arguments. Either cmd or shell"`
	Shell     string            `json:"shell,omitempty" doc:"Run with /bin/sh -c"`
	Cwd       string            `json:"cwd,omitempty"`
	User      string            `json:"user,omitempty" doc:"Default: root"`
	Env       map[string]string `json:"env,omitempty" doc:"Not kept"`
	Stdin     string            `json:"stdin,omitempty" doc:"May be a secret: it is in no answer, history, event or log, and not stored"`
	TimeoutMs int               `json:"timeout_ms,omitempty" doc:"Default: as long as the sandbox"`
	OnExit    *RunOnExit        `json:"on_exit,omitempty" doc:"Not there: the sandbox stays"`
}

// HeaderStopAfter goes from the node to the guest with a background exec: end it
// after that many milliseconds. A guest that does has it in its answer too.
const HeaderStopAfter = "X-Safepit-Stop-After"

// Exec is r as the guest takes it, but for its TimeoutMs: see HeaderStopAfter.
func (r RunRequest) Exec() ExecRequest {
	return ExecRequest{Cmd: r.Cmd, Shell: r.Shell, Cwd: r.Cwd, User: r.User, Env: r.Env, Stdin: r.Stdin, Background: true}
}

// RunOnExit is what happens to a sandbox when its command has ended.
type RunOnExit struct {
	DeleteAfterSec int `json:"delete_after_sec" doc:"0: at once. At most 86400"`
}

// MaxDeleteAfterSec bounds RunOnExit.DeleteAfterSec.
const MaxDeleteAfterSec = 86400

// The values of SandboxRun.State.
const (
	RunRunning = "running"
	RunExited  = "exited"
	// RunInterrupted: nobody knows how far the command came.
	RunInterrupted = "interrupted"
)

// RunMaxRun is a SandboxRun.Reason.
const RunMaxRun = PausedByMaxRun

// SandboxRun is how the command of a sandbox goes, or went.
type SandboxRun struct {
	State     string     `json:"state" enum:"running,exited,interrupted"`
	PID       int        `json:"pid,omitempty"`
	StartedAt time.Time  `json:"started_at"`
	ExitedAt  *time.Time `json:"exited_at,omitempty"`
	ExitCode  *int       `json:"exit_code,omitempty" doc:"With exited"`
	OOMKilled bool       `json:"oom_killed,omitempty"`
	TimedOut  bool       `json:"timed_out,omitempty"`
	Error     string     `json:"error,omitempty"`
	Reason    string     `json:"reason,omitempty" enum:"max_run" doc:"With interrupted: it was stopped because the sandbox ran for as long as its owner may"`
	OnExit    *RunOnExit `json:"on_exit,omitempty"`
}

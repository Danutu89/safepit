package proto

import "time"

// The history of a sandbox: what ran in it through exec, and the end of what
// each command printed. Its node keeps it, also while the sandbox is paused or
// hibernated.

// HeaderExecID is on the answer of an exec: the ID of its ExecRecord.
const HeaderExecID = "X-Safepit-Exec-Id"

// The states of an ExecRecord.
const (
	ExecRunning = "running"
	ExecExited  = "exited" // or could not start: Error says why
	// ExecBackground is a command that was left running with a PID. The list of
	// processes says how it goes on, and its output is in the sandbox.
	ExecBackground = "background"
	// ExecInterrupted is a command whose answer broke off: its caller went away,
	// or the sandbox did. It may have run, in part or in full.
	ExecInterrupted = "interrupted"
)

// ExecRecord is one command of the history. The environment and the stdin of
// the request aren't kept: they often hold secrets.
type ExecRecord struct {
	ID string `json:"id"`
	// Cmd, Shell, Cwd, User and Background are as in ExecRequest.
	Cmd        []string `json:"cmd,omitempty"`
	Shell      string   `json:"shell,omitempty"`
	Cwd        string   `json:"cwd,omitempty"`
	User       string   `json:"user,omitempty"`
	Background bool     `json:"background,omitempty"`
	// CmdTruncated: the command was too long, and only its beginning is here.
	CmdTruncated bool   `json:"cmd_truncated,omitempty"`
	State        string `json:"state"`
	// ExitCode is only there once the command exited.
	ExitCode   *int      `json:"exit_code,omitempty"`
	OOMKilled  bool      `json:"oom_killed,omitempty"`
	OOMKills   int       `json:"oom_kills,omitempty"` // as in ExecResult
	TimedOut   bool      `json:"timed_out,omitempty"`
	Error      string    `json:"error,omitempty"`
	PID        int       `json:"pid,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	DurationMs int64     `json:"duration_ms"`
	// Truncated: the history doesn't have all that the command printed, only
	// the end of it, or nothing any more.
	Truncated bool    `json:"truncated,omitempty"`
	By        *ExecBy `json:"by,omitempty" doc:"Not there: it ran before the server kept it, or its node is too old"`
}

// ExecOutput is an ExecRecord with the end of what the command printed.
type ExecOutput struct {
	ExecRecord
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

// ValidExecID reports whether id may be that of an ExecRecord.
func ValidExecID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

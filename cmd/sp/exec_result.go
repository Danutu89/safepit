package main

import (
	"cmp"
	"errors"
	"strings"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// The exit codes of `sp exec` that are not the command's own. They are those
// of timeout(1), of a shell and of docker, which agents and scripts know.
const (
	exitTimedOut    = 124
	exitTrouble     = 125 // of sp itself: the command did not run, or nobody knows how it ended
	exitCannotRun   = 126
	exitNotFound    = 127
	exitInterrupted = 130
	exitKilled      = 137
)

// The signals of Linux, where every command runs, by the names Go gives them.
var linuxSignals = map[string]int{
	"hangup": 1, "interrupt": 2, "quit": 3, "illegal instruction": 4, "trace/breakpoint trap": 5,
	"aborted": 6, "bus error": 7, "floating point exception": 8, "killed": 9, "user defined signal 1": 10,
	"segmentation fault": 11, "user defined signal 2": 12, "broken pipe": 13, "alarm clock": 14, "terminated": 15,
}

// execExit is the exit code for a command that ended with code. The guest
// answers -1 for what has no exit code, and says why only in words.
func execExit(code int, timedOut, oomKilled bool, why string) int {
	if code >= 0 {
		return code
	}
	if timedOut || why == "timed out" {
		return exitTimedOut
	}
	if oomKilled {
		return exitKilled
	}
	if name, ok := strings.CutPrefix(why, "signal: "); ok {
		name, _, _ = strings.Cut(name, " (") // (core dumped)
		if n := linuxSignals[name]; n > 0 {
			return 128 + n
		}
	}
	return cmp.Or(startExit(why), 1)
}

// startExit is the exit code for a command that did not start because of why,
// or 0 when why is about something else.
func startExit(why string) int {
	switch {
	case strings.HasPrefix(why, "chdir "):
		return exitTrouble // a wrong --cwd: nothing is wrong with the command
	case !strings.HasPrefix(why, `exec: "`) && !strings.HasPrefix(why, "fork/exec "):
		return 0
	case strings.HasSuffix(why, "executable file not found in $PATH"), strings.HasSuffix(why, "no such file or directory"):
		return exitNotFound
	}
	return exitCannotRun
}

// startErrorExit is startExit for a command whose start was refused with err.
func startErrorExit(err error) int {
	var ae *client.APIError
	if errors.As(err, &ae) {
		return cmp.Or(startExit(ae.Message), exitTrouble)
	}
	return exitTrouble
}

// execHint says what to type instead, for the usual reasons that a command
// isn't found, or "".
func execHint(id string, req proto.ExecRequest) string {
	if len(req.Cmd) == 0 {
		return ""
	}
	switch name := req.Cmd[0]; {
	case strings.HasPrefix(name, "-"):
		return "what follows the sandbox id is the command; the flags of sp go before it: sp exec " + name + " ... " + id + " <cmd...>"
	case len(req.Cmd) == 1 && strings.ContainsAny(name, " |&;<>$"):
		return "for a command line in one string: sp exec --shell " + shellQuote(name) + " " + id
	}
	return ""
}

// execJSON is what `sp exec --json` prints: the fields of proto.ExecResult,
// all of them every time, with the exit code that sp exits with.
type execJSON struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMs int64  `json:"duration_ms"`
	TimedOut   bool   `json:"timed_out"`
	OOMKilled  bool   `json:"oom_killed"`
	OOMKills   int    `json:"oom_kills"`
	Truncated  bool   `json:"truncated"`
	Error      string `json:"error"`
}

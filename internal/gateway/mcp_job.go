package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// The tool job: the background processes of a sandbox, those that exec started
// with background=true and those that outlived its wait_ms.

var jobTool = mcpTool{
	Name: "job",
	Description: "Follow what exec left running: list the jobs, show the output of one (logs), wait for its end, or kill it with all it started. " +
		"Output is from byte offset on, or the beginning and the end.",
	InputSchema: strictObj(map[string]any{
		"action":  choice("", "list", "logs", "wait", "kill"),
		"job":     integer("From exec or list"),
		"offset":  integer(""),
		"wait_ms": integer("As in exec; with logs, wait for output after offset (default 0)"),
	}, "action"),
}

const (
	maxJobsListed = 50
	maxJobCommand = 200
)

func (s *Server) jobTool(ctx context.Context, nc *nodeConn, gc *guest.Client, a toolArgs) (string, bool) {
	wait, err := waitMs(a.WaitMs)
	switch {
	case err != nil:
		return err.Error(), true
	case !slices.Contains([]string{"list", "logs", "wait", "kill"}, a.Action):
		return "action must be list, logs, wait or kill", true
	case a.Action != "list" && a.Job <= 0:
		return "job is required with action=" + a.Action + "; action=list shows the jobs", true
	case a.Offset != nil && *a.Offset < 0:
		return "offset must not be negative", true
	}
	list, err := gc.Procs(ctx)
	if err != nil {
		return guestErr(ctx, nc, err), true
	}
	if a.Action == "list" {
		return jobList(list), false
	}
	find := func() (p proto.Process, ok bool) {
		i := slices.IndexFunc(list, func(p proto.Process) bool { return p.PID == a.Job })
		if i < 0 {
			return p, false
		}
		return list[i], true
	}
	p, ok := find()
	if !ok {
		return fmt.Sprintf("there is no job %d. %s", a.Job, jobList(list)), true
	}
	until := time.Duration(wait) * time.Millisecond
	was := p.Running
	switch a.Action {
	case "logs":
		if a.WaitMs == nil {
			until = 0
		}
	case "kill":
		// Also one that ended: something it started may still run.
		if err := gc.Kill(ctx, p.PID); err != nil {
			return guestErr(ctx, nc, err), true
		}
		until = 3 * time.Second
	}
	// The guest has no call that waits. A job keeps the sandbox awake by itself.
	deadline := time.Now().Add(until)
	for pause := 50 * time.Millisecond; p.Running; pause = min(2*pause, time.Second) {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		if a.Action == "logs" {
			_, _, end, err := gc.ProcLog(ctx, p.PID, math.MaxInt64, 0)
			if err != nil {
				return jobLogErr(ctx, nc, p, err)
			}
			if a.Offset == nil && end > 0 || a.Offset != nil && end > *a.Offset {
				break
			}
		}
		select {
		case <-ctx.Done():
			return "the wait was cancelled", true
		case <-time.After(min(pause, left)):
		}
		if list, err = gc.Procs(ctx); err != nil {
			return guestErr(ctx, nc, err), true
		}
		if p, ok = find(); !ok {
			return fmt.Sprintf("job %d is gone", a.Job), true
		}
	}
	if a.Action == "wait" || a.Action == "logs" {
		return jobOutput(ctx, nc, gc, p, a.Offset)
	}
	switch {
	case !was:
		return fmt.Sprintf("job %d had %s already; what it left running, if anything, was killed", p.PID, jobState(p)), false
	case p.Running:
		return fmt.Sprintf("job %d was told to end, but it still runs; look again with action=wait", p.PID), true
	}
	return fmt.Sprintf("job %d was killed; action=logs shows what it printed", p.PID), false
}

func jobState(p proto.Process) string {
	switch {
	case p.Running:
		return "been running for " + seconds(max(0, time.Since(p.StartedAt).Milliseconds())) + jobKills(p)
	case p.OOMKilled:
		return "ended: the sandbox ran out of memory and killed it"
	case p.TimedOut:
		return "ended: killed after its timeout_ms"
	case p.ExitCode < 0:
		return "ended: killed by a signal"
	}
	return fmt.Sprintf("ended with exit_code %d", p.ExitCode) + jobKills(p)
}

func jobKills(p proto.Process) string {
	if p.OOMKills == 0 {
		return ""
	}
	return fmt.Sprintf(" (out of memory: %d killed in the sandbox meanwhile)", p.OOMKills)
}

// jobList shows the jobs, those that run first, then the latest.
func jobList(list []proto.Process) string {
	if len(list) == 0 {
		return "There are no jobs: exec starts one with background=true, or when a command outlives its wait_ms."
	}
	slices.SortFunc(list, func(a, b proto.Process) int {
		if a.Running != b.Running {
			return map[bool]int{true: -1, false: 1}[a.Running]
		}
		return b.StartedAt.Compare(a.StartedAt)
	})
	var b strings.Builder
	b.WriteString("Jobs:\n")
	for i, p := range list {
		if i == maxJobsListed {
			fmt.Fprintf(&b, "[%d more, all older]\n", len(list)-i)
			break
		}
		cmd := strings.Join(p.Cmd, " ")
		if len(p.Cmd) == 3 && p.Cmd[0] == "/bin/sh" && p.Cmd[1] == "-c" {
			cmd = p.Cmd[2]
		}
		cmd = strings.Join(strings.Fields(cmd), " ")
		if len(cmd) > maxJobCommand {
			cmd = cmd[:cutBefore(cmd, maxJobCommand)] + "..."
		}
		fmt.Fprintf(&b, "job %d has %s: %s\n", p.PID, jobState(p), cmd)
	}
	return b.String()
}

// jobOutput shows the state of a job and a part of what it printed: from offset
// on, or the beginning and the end.
func jobOutput(ctx context.Context, nc *nodeConn, gc *guest.Client, p proto.Process, offset *int64) (string, bool) {
	at := int64(0)
	if offset != nil {
		at = *offset
	}
	part, from, end, err := gc.ProcLog(ctx, p.PID, at, mcpMaxText)
	if err != nil {
		return jobLogErr(ctx, nc, p, err)
	}
	text, next := string(part), from+int64(len(part))
	gap := int64(0) // where what is left out begins, or 0
	if offset == nil && next < end {
		text = text[:cutBefore(text, headRoom(mcpMaxText))]
		gap = from + int64(len(text))
		room := mcpMaxText - headRoom(mcpMaxText)
		part, from, _, err = gc.ProcLog(ctx, p.PID, end-int64(room), room)
		if err != nil {
			return jobLogErr(ctx, nc, p, err)
		}
		tail := string(part)
		skip := cutAfter(tail, 0)
		text += fmt.Sprintf("\n[... %d bytes left out here; offset=%d goes on from them ...]\n", from+int64(skip)-gap, gap) + tail[skip:]
		next = from + int64(len(part))
	}
	if next < end || p.Running { // the rest of a character may come with the next part
		if cut := wholeRunes(text); cut > 0 {
			next -= int64(len(text) - cut)
			text = text[:cut]
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "job %d has %s\n", p.PID, jobState(p))
	switch {
	case end == 0:
		b.WriteString("it printed nothing" + map[bool]string{true: " so far"}[p.Running] + "\n")
	case text == "" && offset != nil:
		fmt.Fprintf(&b, "nothing new: the output ends at byte %d\n", end)
	default:
		if gap > 0 {
			fmt.Fprintf(&b, "--- output of %d bytes ---\n", end)
		} else {
			fmt.Fprintf(&b, "--- output, bytes %d to %d of %d ---\n", from, next, end)
		}
		b.WriteString(strings.ToValidUTF8(text, "\ufffd"))
		if !strings.HasSuffix(text, "\n") {
			b.WriteString("\n")
		}
		switch {
		case next < end:
			fmt.Fprintf(&b, "[there is more: go on with offset=%d]\n", next)
		case p.Running:
			fmt.Fprintf(&b, "[what comes next starts at offset=%d]\n", next)
		}
	}
	return b.String(), false
}

// wholeRunes is how much of text there is before a character that its end cuts.
func wholeRunes(text string) int {
	for i := len(text) - 1; i >= 0 && i > len(text)-utf8.UTFMax; i-- {
		if utf8.RuneStart(text[i]) {
			if !utf8.FullRuneInString(text[i:]) {
				return i
			}
			break
		}
	}
	return len(text)
}

// jobLogErr is for a job whose log can't be read: only the last ones that ended
// keep theirs.
func jobLogErr(ctx context.Context, nc *nodeConn, p proto.Process, err error) (string, bool) {
	var se *guest.StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return fmt.Sprintf("job %d has %s; its output isn't kept any more", p.PID, jobState(p)), false
	}
	return guestErr(ctx, nc, err), true
}

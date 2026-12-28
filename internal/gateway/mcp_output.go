package gateway

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What a tool answers goes into the context of a model, which pays for it again
// with every step after it.
const (
	// mcpMaxText is the most bytes of output or file that one answer has.
	mcpMaxText = 30_000
	// How long exec and job wait, unless they are asked to; and the most that
	// they do. Some clients give up on a call after 60 s.
	mcpWaitMs    = 45_000
	mcpMaxWaitMs = 50_000
)

// waitMs is the wait_ms that a tool was called with, or the default.
func waitMs(asked *int) (int, error) {
	switch {
	case asked == nil:
		return mcpWaitMs, nil
	case *asked < 0:
		return 0, fmt.Errorf("wait_ms must be from 0 to %d", mcpMaxWaitMs)
	}
	return min(*asked, mcpMaxWaitMs), nil
}

// execTool runs a command. That it exited with something else than 0 is a
// result like any other: isError is for a command that didn't run to its end.
func (s *Server) execTool(ctx context.Context, sb store.Sandbox, nc *nodeConn, gc *guest.Client, a toolArgs) (string, bool) {
	if a.Command == "" {
		return "command is required", true
	}
	wait, err := waitMs(a.WaitMs)
	if err != nil {
		return err.Error(), true
	}
	if a.TimeoutMs < 0 {
		return "timeout_ms must be positive", true
	}
	req := proto.ExecRequest{Shell: a.Command, Cwd: a.Cwd, User: a.User, TimeoutMs: a.TimeoutMs, Background: a.Background}
	if !a.Background {
		req.WaitMs = max(wait, 1) // 0 would be to wait for its end. A guest too old to know it does that anyway
	}
	defer s.usage(ctx, sb, "exec")
	res, err := gc.Exec(ctx, req)
	if err != nil {
		msg := guestErr(ctx, nc, err)
		if msg == answerCut {
			msg += "; the command may have run, in part or in full"
		}
		return msg, true
	}
	return execText(a, res)
}

// notStarted reports whether res is of a command that never ran. The guest says
// it only with the reason, where a command that a signal ended has one too.
func notStarted(res proto.ExecResult) bool {
	return res.ExitCode == -1 && res.Error != "" && !res.TimedOut && !res.OOMKilled && !leftBehind(res) &&
		!strings.HasPrefix(res.Error, "signal: ") && !strings.HasPrefix(res.Error, "some of the output was lost")
}

// leftBehind reports whether the command itself exited with 0, but something it
// started went on and held its output.
func leftBehind(res proto.ExecResult) bool { return res.Error == exec.ErrWaitDelay.Error() }

func execText(a toolArgs, res proto.ExecResult) (string, bool) {
	if notStarted(res) || a.Background && res.Error != "" {
		return "could not start: " + res.Error, true
	}
	if a.Background {
		return fmt.Sprintf("started in the background as job %d; the tool job shows its output (logs), waits for its end (wait) or ends it (kill)", res.PID), false
	}
	var b strings.Builder
	switch {
	case res.Running:
		fmt.Fprintf(&b, "still running after %s, and it goes on as job %d. Use the tool job: %s\n",
			seconds(res.DurationMs), res.PID, jobNext(res))
	case leftBehind(res):
		b.WriteString("exit_code: 0\nnote: a process that it started is still running, but its output is closed now; start servers with background=true\n")
	default:
		fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	}
	switch {
	case res.OOMKilled:
		b.WriteString("killed: the sandbox ran out of memory; use less, or a sandbox with more memory\n")
	case res.TimedOut:
		fmt.Fprintf(&b, "timed out: killed after %s; give it a larger timeout_ms, or background=true\n", seconds(res.DurationMs))
	case res.Error != "" && !leftBehind(res):
		b.WriteString("error: " + res.Error + "\n")
	}
	stdout, stderr, cut := clipBoth(res.Stdout, res.Stderr)
	switch {
	case res.Truncated && !guestCut.MatchString(res.Stdout) && !guestCut.MatchString(res.Stderr):
		// From an older guest-agent, which kept the beginning.
		b.WriteString("output truncated: its end is lost; send the output to a file (command > /tmp/out 2>&1) to read it with read_file or grep\n")
	case cut && res.Running:
		b.WriteString("output truncated: the beginning and the end are below; job with action=logs and offset=0 reads all of it\n")
	case cut || res.Truncated:
		b.WriteString("output truncated: the beginning and the end are below; for the rest send the output to a file (command > /tmp/out 2>&1) and use read_file or grep on it\n")
	}
	if stdout != "" {
		b.WriteString("--- stdout ---\n" + stdout)
		if !strings.HasSuffix(stdout, "\n") {
			b.WriteString("\n")
		}
	}
	if stderr != "" {
		b.WriteString("--- stderr ---\n" + stderr)
	}
	return b.String(), res.TimedOut
}

// jobNext says how to go on with a command that is still running.
func jobNext(res proto.ExecResult) string {
	at := ""
	// Its log goes on after what is in res, unless some bytes changed on the way.
	if out := res.Stdout + res.Stderr; out != "" && !res.Truncated && !strings.Contains(out, "\ufffd") {
		at = fmt.Sprintf(" and offset=%d", len(out))
	}
	return fmt.Sprintf("action=wait with job=%d%s for its end and the output that is still to come, action=kill to stop it", res.PID, at)
}

func seconds(ms int64) string {
	return strconv.FormatFloat(math.Round(float64(ms)/100)/10, 'f', -1, 64) + " s"
}

// guestCut is the line that the guest puts where it left something out.
var guestCut = regexp.MustCompile(`\n\[safepit: (\d+) bytes of output left out here\]\n`)

// clipBoth makes two streams fit in one answer: the shorter one leaves the room
// that it doesn't need to the other.
func clipBoth(stdout, stderr string) (string, string, bool) {
	if len(stdout)+len(stderr) <= mcpMaxText {
		return stdout, stderr, false
	}
	half := mcpMaxText / 2
	return clip(stdout, max(half, mcpMaxText-len(stderr))), clip(stderr, max(half, mcpMaxText-len(stdout))), true
}

// clip keeps the beginning and the end of a text that is longer than limit,
// whole characters, and says in between how much is missing.
func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	head, tail := text[:cutBefore(text, limit/2)], text[cutAfter(text, len(text)-(limit-limit/2)):]
	left := int64(len(text) - len(head) - len(tail))
	if m := guestCut.FindStringSubmatchIndex(text); m != nil && m[0] >= len(head) && m[1] <= len(text)-len(tail) {
		n, _ := strconv.ParseInt(text[m[2]:m[3]], 10, 64)
		left += n - int64(m[1]-m[0])
	}
	return fmt.Sprintf("%s\n[... %d bytes left out here ...]\n%s", head, left, tail)
}

// cutBefore is the last place up to at where text can be cut between two characters.
func cutBefore(text string, at int) int {
	for i := at; i > 0 && i > at-utf8.UTFMax; i-- {
		if utf8.RuneStart(text[i]) {
			return i
		}
	}
	return at
}

// cutAfter is the first such place from at on.
func cutAfter(text string, at int) int {
	for i := at; i < len(text) && i < at+utf8.UTFMax; i++ {
		if utf8.RuneStart(text[i]) {
			return i
		}
	}
	return at
}

// sizeText is a number of bytes for a reader.
func sizeText(n int64) string {
	switch {
	case n < 0:
		return "of unknown size"
	case n < 10_000:
		return fmt.Sprintf("%d bytes", n)
	case n < 1_000_000:
		return fmt.Sprintf("%d KB", n/1000)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/1e6)
}

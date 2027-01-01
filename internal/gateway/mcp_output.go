package gateway

import (
	"context"
	"fmt"
	"math"
	"os/exec"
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
	// mcpMaxText is the most bytes of output or file that one answer has. The
	// tools of the SDKs have the same limit (sdk/testdata/tools.json).
	mcpMaxText = 10_000
	// How long exec and job wait, unless they are asked to; and the most that
	// they do. Some clients give up on a call after 60 s.
	mcpWaitMs    = 45_000
	mcpMaxWaitMs = 50_000
	// What the guest sends of each of the two outputs of a command: more than
	// clip shows of it, and the end that the node keeps for its history.
	mcpKeepHead = 4 << 10
	mcpKeepTail = 32 << 10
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
	res, err := gc.ExecEnds(ctx, req, mcpKeepHead, mcpKeepTail)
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
	case res.OOMKills > 0: // it may have gone on, or failed for another reason
		b.WriteString(oomNote(res.OOMKills))
	}
	switch {
	case res.OOMKilled:
	case res.TimedOut:
		fmt.Fprintf(&b, "timed out: killed after %s; give it a larger timeout_ms, or background=true\n", seconds(res.DurationMs))
	case res.Error != "" && !leftBehind(res):
		b.WriteString("error: " + res.Error + "\n")
	}
	stdout, stderr, cut := clipBoth(res.Stdout, res.Stderr)
	switch {
	case res.Truncated && !guestCut.MatchString(res.Stdout) && !guestCut.MatchString(res.Stderr):
		// From an older guest-agent, which kept the beginning.
		b.WriteString("output truncated: its end is lost; " + restOf(a, res.Stdout) + "\n")
	case cut && res.Running:
		fmt.Fprintf(&b, "output truncated: the beginning and the end are below; job with action=logs and offset=%d goes on from the gap\n", logGap(res))
	case cut || res.Truncated:
		b.WriteString("output truncated: the beginning and the end are below; " + restOf(a, headOf(res)) + "\n")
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

// oomNote is for a command that was not killed itself. One that fails because a
// child was shows only an exit code, such as make without its compiler.
func oomNote(kills int) string {
	return fmt.Sprintf("out of memory: %d killed in the sandbox while this ran, by it or beside it; use less, or a sandbox with more memory\n", kills)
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
var guestCut = guest.LeftOut

// clipBoth makes two streams fit in one answer: the shorter one leaves the room
// that it doesn't need to the other.
func clipBoth(stdout, stderr string) (string, string, bool) {
	if len(stdout)+len(stderr) <= mcpMaxText {
		return stdout, stderr, false
	}
	return clip(stdout, roomBeside(stderr)), clip(stderr, roomBeside(stdout)), true
}

// roomBeside is how much of the other stream an answer has next to this one.
func roomBeside(other string) int { return max(mcpMaxText/2, mcpMaxText-len(other)) }

// headOf is what an answer shows of stdout before the gap.
func headOf(res proto.ExecResult) string {
	head := res.Stdout[:headLen(res.Stdout, roomBeside(res.Stderr))]
	if m := guestCut.FindStringIndex(head); m != nil {
		head = head[:m[0]]
	}
	return head
}

// logGap is an offset in the log of a command that still runs, from which on is
// all that its answer left out. The log has stdout and stderr as they came, and
// a byte that isn't UTF-8 is longer in res, so it may be a bit before the gap.
func logGap(res proto.ExecResult) int {
	at := math.MaxInt
	for _, s := range [][2]string{{res.Stdout, res.Stderr}, {res.Stderr, res.Stdout}} {
		if room := roomBeside(s[1]); len(s[0]) > room {
			head := s[0][:headLen(s[0], room)]
			at = min(at, len(head)-2*strings.Count(head, "\ufffd"))
		}
	}
	return at
}

// clip keeps the beginning and the end of a text that is longer than limit,
// whole characters, and says in between how much is missing. The end has more
// room: what went wrong stands there.
func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	head, tail := text[:headLen(text, limit)], text[cutAfter(text, len(text)-(limit-headRoom(limit))):]
	left := int64(len(text) - len(head) - len(tail))
	if m := guestCut.FindStringSubmatchIndex(text); m != nil && m[0] >= len(head) && m[1] <= len(text)-len(tail) {
		n, _ := strconv.ParseInt(text[m[2]:m[3]], 10, 64)
		left += n - int64(m[1]-m[0])
	}
	return fmt.Sprintf("%s\n[... %d bytes left out here ...]\n%s", head, left, tail)
}

// headRoom is how much of limit goes to the beginning.
func headRoom(limit int) int { return limit * 3 / 10 }

// headLen is how much clip keeps of the beginning of text.
func headLen(text string, limit int) int {
	if len(text) <= limit {
		return len(text)
	}
	return cutBefore(text, headRoom(limit))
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

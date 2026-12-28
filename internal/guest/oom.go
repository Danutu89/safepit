package guest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// oomCounters are the files in which the kernel counts the processes it killed
// for memory, as a line "oom_kill N". In a container the first one counts only
// its own; a VM has only the second, which there is about the VM alone.
var oomCounters = []string{"/sys/fs/cgroup/memory.events", "/proc/vmstat"}

// oomKills is how many processes the kernel killed for memory so far. It is
// false where nothing says it: macOS, and gVisor, where the host kills the
// whole sandbox instead.
func (s *Server) oomKills() (int64, bool) {
	for _, path := range s.oomCounters {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
				n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

// watchOOM is called before a command starts. What it returns says, from how
// the command ended, whether the kernel killed it for memory. The kernel counts
// a kill before it sends the signal, so the count is never behind.
//
// The count is of the whole sandbox: a command that somebody else killed with
// SIGKILL while the kernel killed another one is taken for the victim too.
func (s *Server) watchOOM() func(ctx context.Context, err error) bool {
	before, ok := s.oomKills()
	return func(ctx context.Context, err error) bool {
		if !ok || !sigkilled(err) || (ctx != nil && ctx.Err() != nil) {
			return false // the last one: the agent itself killed it
		}
		after, ok := s.oomKills()
		return ok && after > before
	}
}

// sigkilled reports whether SIGKILL ended a command, or the last command of a
// shell, which then exits with 137.
func sigkilled(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal() == syscall.SIGKILL
	}
	return ee.ExitCode() == 128+int(syscall.SIGKILL)
}

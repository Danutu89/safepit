package runtime

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"
)

// killStrays kills the runsc processes of the sandbox only, or of every sandbox
// of this node when only is empty, and returns whose they were. It reads the
// command line of each process on the machine once or twice, so it is for the
// start of a node and for a sandbox that failed to start. What it isn't sure of
// it leaves alone, and logs.
func (g *GVisor) killStrays(only string) (ids []string) {
	if g.Run != nil {
		return nil // no real runsc
	}
	s, err := g.strays()
	if err != nil {
		slog.Warn("runtime/gvisor: can't look for processes left by runsc", "err", err)
		return nil
	}
	skipped := map[int]bool{}
	err = untilGone(func() (bool, error) {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return true, err
		}
		done := true
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || skipped[pid] {
				continue
			}
			id := s.owner(cmdline(pid))
			if id == "" || only != "" && id != only {
				continue
			}
			switch killed, err := s.kill(pid, id); {
			case err != nil:
				skipped[pid] = true
				slog.Warn("runtime/gvisor: a process looks like one of runsc's, and is left alone", "sandbox", id, "pid", pid, "err", err)
			case killed:
				done = false // look again: it may take a moment, or have started another
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		if done {
			return true, nil
		}
		return false, errors.New("still running")
	})
	if err != nil {
		slog.Warn("runtime/gvisor: processes left by runsc", "sandboxes", ids, "err", err)
	}
	return ids
}

// kill kills pid if it is runsc's, for the sandbox id. The handle comes first:
// what is then read of the pid is of the process that the signal goes to, or of
// a later one, and then that signal reaches nobody.
func (s gvStrays) kill(pid int, id string) (bool, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err == unix.ESRCH {
		return false, nil
	} else if err != nil {
		return false, os.NewSyscallError("pidfd_open", err)
	}
	defer unix.Close(fd)
	exe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if s.owner(cmdline(pid)) != id {
		return false, nil // it ended in the meantime, or runs something else now
	}
	if err != nil {
		return false, err
	}
	if !s.runs(exe) {
		return false, fmt.Errorf("it runs %s, not this node's runsc", exe)
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && err != unix.ESRCH {
		return false, os.NewSyscallError("pidfd_send_signal", err)
	}
	return true, nil
}

// cmdline is the command line of a process; of one that ended it is empty.
func cmdline(pid int) string {
	b, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	return string(b)
}

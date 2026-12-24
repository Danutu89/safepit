//go:build unix

package guest

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// configureProc puts the command in its own process group, so that a timeout or
// a kill takes down its descendants too, not just the direct child (killTree).
func configureProc(c *exec.Cmd, withCancel bool) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if !withCancel {
		return
	}
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		killTree(c.Process.Pid)
		return nil
	}
}

func killGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// groupAlive reports whether any process is left in the group. A permission
// error still means that there is one.
func groupAlive(pid int) bool {
	return syscall.Kill(-pid, 0) != syscall.ESRCH
}

// holderStart keeps killTree (Lock) away from a holder that is being started
// (RLock). Go forks with vfork: a holder stopped before its exec blocks the
// thread that started it, then the garbage collector that waits for the thread,
// and with it the whole agent.
var holderStart sync.RWMutex

// holdGroup puts a child in the group that exits at once and that nobody reaps
// until the group is released (cmdGroup.holder).
func holdGroup(pid int) (*exec.Cmd, error) {
	c := exec.Command("/bin/sh", "-c", ":")
	c.Env, c.Dir = []string{}, "/"
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pid}
	holderStart.RLock()
	defer holderStart.RUnlock()
	if err := c.Start(); err != nil {
		return nil, err
	}
	return c, nil
}

// EndCommands ends, from outside, everything started by the commands of an
// agent with SharedHost, whether or not it answers. The agent is stopped first
// and stays so, for the caller to kill: stopped, it starts nothing more and
// reaps nothing. Each group with something in it has a child of the agent, the
// command or the holder, so its number can't have become a stranger's.
func EndCommands(agent *os.Process) error {
	if err := agent.Signal(syscall.SIGSTOP); err != nil {
		return err
	}
	for range 200 {
		stopped, left := false, false
		groups, alive := map[int]bool{}, map[int]bool{}
		for _, p := range listProcs() {
			if p.pid == agent.Pid {
				stopped = p.state == 'T'
			}
			if p.ppid == agent.Pid && p.pgrp != agent.Pid && p.pgrp != syscall.Getpgrp() {
				groups[p.pgrp] = true
			}
			if p.state != 'Z' {
				alive[p.pgrp] = true
				// Just forked, on its way to a group of its own.
				left = left || p.ppid == agent.Pid && p.pgrp == agent.Pid
			}
		}
		for g := range groups {
			if alive[g] {
				left = true
				killTree(g)
			}
		}
		if stopped && !left {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the commands of the sandbox didn't end in 2s")
}

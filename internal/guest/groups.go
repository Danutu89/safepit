package guest

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

// cmdGroup is the process group of one command.
type cmdGroup struct {
	mu      sync.Mutex
	pid     int
	running bool // the command itself, the group's leader
	gone    bool // the whole process group has exited
	// holder is a child of the agent that joined the group and exited, but isn't
	// reaped: until it is, the system gives the group's number to nobody else.
	// Only with Config.SharedHost.
	holder *exec.Cmd
}

// kill takes down the whole process group and what it started. Its leader may have exited long
// ago (`server &` in a shell), so running says nothing about the rest.
func (g *cmdGroup) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.groupGone() {
		killTree(g.pid)
	}
}

// groupGone reports whether the group is empty, and remembers it: the system
// keeps the number reserved only while the group has members. Call with mu held.
func (g *cmdGroup) groupGone() bool {
	if !g.running && !g.gone {
		g.gone = !groupAlive(g.pid)
	}
	return g.gone
}

// release forgets the group; its number may be anybody's from now on.
func (g *cmdGroup) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gone = true
	if g.holder != nil {
		_ = g.holder.Wait()
		g.holder = nil
	}
}

// procStat is what the agent looks at in a process.
type procStat struct {
	pid, ppid, pgrp int
	session         int  // only on Linux
	state           byte // 'T' stopped, 'Z' exited and not reaped, or another
}

var errClosed = errors.New("the agent is stopping")

// start starts c, the leader of g. Close waits for the starts under way and
// refuses the next ones, so it knows every group.
func (s *Server) start(c *exec.Cmd, g *cmdGroup) error {
	s.starting.RLock()
	defer s.starting.RUnlock()
	if s.closed && s.cfg.SharedHost {
		return errClosed
	}
	if err := c.Start(); err != nil {
		return startError(c, err)
	}
	g.pid, g.running = c.Process.Pid, true
	if err := s.track(g); err != nil {
		g.kill()
		_ = c.Wait()
		return err
	}
	return nil
}

// errTimedOut is a command that didn't end before the deadline of its context.
var errTimedOut = errors.New("timed out")

// lostOutputError is a command some of whose output could not be read.
type lostOutputError struct {
	exit  error // of the command itself, or nil
	cause error
}

func (e *lostOutputError) Error() string { return "some of the output was lost: " + e.cause.Error() }
func (e *lostOutputError) Unwrap() error { return e.exit }

// run is c.Run for a command of ctx whose group Close must know. How it ended is
// settled when its process exits; its output may take longer to reach a client.
func (s *Server) run(ctx context.Context, c *exec.Cmd) error {
	return s.runIn(ctx, c, &cmdGroup{}, func() {})
}

// runIn is run with the group g, which has its PID when started is called.
func (s *Server) runIn(ctx context.Context, c *exec.Cmd, g *cmdGroup, started func()) error {
	ended := func(err error) error {
		if err != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			return errTimedOut
		}
		return err
	}
	pipes, err := newPipes(c)
	if err != nil {
		return err
	}
	if err := s.start(c, g); err != nil {
		pipes.drop()
		return ended(err)
	}
	started()
	pipes.started()
	err = ended(c.Wait())
	g.mu.Lock()
	g.running = false
	g.mu.Unlock()
	err = pipes.wait(err)
	s.leaderExited()
	return err
}

// track remembers the group of a command that has just started, before anybody
// waits for it: until then its number is certainly its own.
func (s *Server) track(g *cmdGroup) error {
	if !s.cfg.SharedHost {
		return nil
	}
	h, err := holdGroup(g.pid)
	if err != nil {
		return fmt.Errorf("hold the process group: %w", err)
	}
	g.mu.Lock()
	g.holder = h
	g.mu.Unlock()
	s.mu.Lock()
	s.groups[g] = struct{}{}
	s.mu.Unlock()
	return nil
}

// leaderExited drops the groups that have nothing left in them.
func (s *Server) leaderExited() {
	if !s.cfg.SharedHost {
		return
	}
	groups := s.trackedGroups()
	if len(groups) == 0 {
		return
	}
	pgrps := make(map[int]bool, len(groups))
	for _, g := range groups {
		pgrps[g.pid] = true
	}
	procs := listGroups(pgrps)
	for _, g := range groups {
		if g.onlyHolderLeft(procs) {
			g.release()
			s.forget(g)
		}
	}
}

// onlyHolderLeft reports whether procs shows the holder and nothing alive
// beside it. Nothing can be added to such a group, so it stays that way.
func (g *cmdGroup) onlyHolderLeft(procs []procStat) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running || g.holder == nil {
		return false
	}
	seen := false
	for _, p := range procs {
		switch {
		case p.pid == g.holder.Process.Pid:
			seen = true
		case p.pgrp == g.pid && p.state != 'Z':
			return false
		}
	}
	return seen
}

func (s *Server) trackedGroups() []*cmdGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*cmdGroup, 0, len(s.groups))
	for g := range s.groups {
		out = append(out, g)
	}
	return out
}

func (s *Server) forget(g *cmdGroup) {
	s.mu.Lock()
	delete(s.groups, g)
	s.mu.Unlock()
}

// closeGroups ends every group with something in it. A process that was just
// being started may miss the first signal, so it looks again, for a second.
func (s *Server) closeGroups() {
	groups := s.trackedGroups()
	if len(groups) == 0 {
		return
	}
	for range 100 {
		alive := map[int]bool{}
		for _, p := range listProcs() {
			if p.state != 'Z' {
				alive[p.pgrp] = true
			}
		}
		left := false
		for _, g := range groups {
			g.mu.Lock()
			if alive[g.pid] && !g.groupGone() {
				left = true
				killTree(g.pid)
			}
			g.mu.Unlock()
		}
		if !left {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, g := range groups {
		g.kill() // also where listProcs shows nothing
		g.release()
		s.forget(g)
	}
}

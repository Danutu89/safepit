package guest

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// Start hooks are executable files in Config.StartHooksDir that run once, in
// lexicographic order, after the sandbox has an environment and an identity.
// They run in the background so a slow hook never delays create, and they
// receive the merged command environment, never anything from the agent's own
// environment that isn't in BaseEnv or Env.

// startHooks triggers the hooks for a snapshot of the merged guest environment.
// A VM booted for a template snapshot stays locked and never gets here; a
// sandbox made from it gets its identity once (or a cold-booted guest its first
// SetEnv). Further SetEnv calls with the same sandbox ID don't run them again.
// A restored or forked VM whose sandbox ID changed runs them again with the new
// environment; the hooks themselves decide what to do with old credentials.
func (s *Server) startHooks(env map[string]string) {
	// The lockable middleware already refuses requests while locked; this keeps
	// a direct call from a template VM from starting hooks before identity.
	if s.locked.Load() {
		return
	}
	id := env["SAFEPIT_SANDBOX_ID"]
	if id == "" {
		id = env["SBX_SANDBOX_ID"]
	}
	s.hooksMu.Lock()
	if s.hooksRan {
		if id == "" || s.hooksID == "" || id == s.hooksID {
			s.hooksMu.Unlock()
			return
		}
	}
	copied := s.hooksRan
	s.hooksRan, s.hooksID = true, id
	s.hooksMu.Unlock()
	if copied {
		s.ownLogs()
	}
	go s.runStartHooks(snapshotMap(env))
}

func snapshotMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// hookEnvironment is the environment a hook receives: the agent's base
// environment plus the merged command environment, sorted so hooks see a
// stable order.
func (s *Server) hookEnvironment(env map[string]string) []string {
	out := make([]string, 0, len(s.cfg.BaseEnv)+len(env))
	out = append(out, s.cfg.BaseEnv...)
	if s.cfg.BaseEnv == nil {
		out = append(out, os.Environ()...)
	}
	out = append(out, sortedEnv(env)...)
	return out
}

func (s *Server) runStartHooks(env map[string]string) {
	dir := s.cfg.StartHooksDir
	names, err := s.hooksIn(dir)
	if err != nil {
		s.log.Warn("start hooks: read directory", "dir", dir, "err", err)
	}
	for _, name := range names {
		s.runStartHook(filepath.Join(dir, name), name, env)
	}
}

// hooksIn returns the names of the hooks in dir, in the order they run in.
func (s *Server) hooksIn(dir string) (names []string, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			s.log.Warn("hooks: stat", "hook", e.Name(), "err", err)
			continue
		}
		// Only regular executable files: no directories, no symlinks, and not
		// files that are merely readable.
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

func (s *Server) runStartHook(path, name string, env map[string]string) {
	c := exec.Command(path)
	c.Dir = s.cfg.Root
	c.Env = s.hookEnvironment(env)
	// Hook output is not echoed into the agent's log: a hook may print whatever
	// it handles, and the log must never carry environment values. It goes into
	// the logs of the sandbox, which are its owner's.
	whole, out, err := s.newLogFile(c)
	if err != nil { // as on a full disk
		s.log.Warn("start hook: its output is not kept", "hook", name, "err", err)
	} else {
		defer out.Close()
		// A service that has given up root may open /dev/stdout by its name.
		_ = out.Chmod(0o622)
		c.Stdout, c.Stderr = out, out
	}
	p := &bgProc{cmd: []string{path}, startedAt: time.Now(), c: c}
	g := &p.cmdGroup
	if err := s.start(c, g); err != nil {
		if whole != nil {
			whole.Close()
			os.Remove(whole.Name())
		}
		s.log.Error("start hook failed to start", "hook", name, "err", err)
		return
	}
	s.log.Info("start hook", "hook", name)
	if whole != nil {
		s.watchLog(&bgLog{p: p, f: whole, path: whole.Name(), source: proto.LogHook + name})
	}
	err = c.Wait()
	g.mu.Lock()
	g.running = false
	p.endedAt = time.Now()
	g.groupGone()
	g.mu.Unlock()
	if s.cfg.SharedHost {
		s.leaderExited()
	}
	if err != nil {
		s.log.Error("start hook failed", "hook", name, "err", err)
	}
}

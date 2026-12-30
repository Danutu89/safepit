package guest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Template hooks are executables in /etc/safepit/template.d. They run in
// lexicographic order in the VM of a template snapshot, before that is taken, so
// that every sandbox made from it finds running what they started.
//
// The VM belongs to nobody then: no identity, no environment of a sandbox, no way
// out through a proxy. The copies are the same to the last byte until each gets
// its identity, which reseeds the kernel's random generator and sets the clock.
// So a hook may only start what keeps no keys, tokens or random state of its own.
//
// A sandbox may boot without a snapshot, and then nobody ran them: whatever needs
// what a hook starts has to be able to start it.

// maxTemplateHook is longer than a service takes to start.
const maxTemplateHook = 90 * time.Second

// runTemplateHooks runs them once: a node also prepares the copies that it only
// tries. An error means that there should be no snapshot. Caller holds identityMu.
func (s *Server) runTemplateHooks(ctx context.Context) error {
	if s.templateHooksRan {
		return nil
	}
	dir := filepath.Join(s.cfg.Root, "etc", "safepit", "template.d")
	names, err := s.hooksIn(dir)
	if err != nil {
		return fmt.Errorf("template hooks: %w", err)
	}
	for _, name := range names {
		if err := s.runTemplateHook(ctx, filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("template hook %s: %w", name, err)
		}
	}
	s.templateHooksRan = true
	return nil
}

func (s *Server) runTemplateHook(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, maxTemplateHook)
	defer cancel()
	// A file, not a pipe: what the hook starts may keep it open.
	out, err := os.CreateTemp("", "template-hook-")
	if err != nil {
		return err
	}
	defer out.Close()
	if err := os.Remove(out.Name()); err != nil {
		return err
	}
	c := exec.CommandContext(ctx, path)
	c.Dir = s.cfg.Root
	c.Env = s.hookEnvironment(s.snapshotEnv())
	c.Stdout, c.Stderr = out, out
	if err := c.Run(); err != nil {
		// There is nothing of anybody in what it says.
		said, _ := io.ReadAll(io.NewSectionReader(out, 0, 4096))
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(said))
	}
	s.log.Info("template hook", "hook", filepath.Base(path))
	return nil
}

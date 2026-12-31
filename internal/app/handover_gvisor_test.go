//go:build linux

package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// A server with real containers is replaced while clients use them. It needs root
// and what the tests of the runtime need (runtime.realGVisor).
func TestRealGVisorServerIsReplaced(t *testing.T) {
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	s, a := newServer(t, func(c *Config) {
		c.Runtime, c.openRuntime = "gvisor", nil
		c.IdleTimeout, c.TickInterval = 2*time.Second, 200*time.Millisecond
		if err := os.Symlink(templates, filepath.Join(c.DataDir, "templates")); err != nil {
			t.Fatal(err)
		}
	})
	if b := a.Status().Blockers; len(b) != 0 {
		t.Fatalf("blockers: %v", b)
	}
	id, idle := s.create(a.URL), s.create(a.URL)
	exec := func(a *App, id, script string) string {
		t.Helper()
		r, err := s.guest(a.URL, id, hcOnce()).Exec(t.Context(), proto.ExecRequest{Shell: script, Cwd: "/"})
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("%s: %+v, %v", script, r, err)
		}
		return r.Stdout
	}
	exec(a, id, "nohup sleep 4343 >/dev/null 2>&1 & echo $! > /pid")
	exec(a, idle, "echo kept > /note")
	waitUntil(t, "the idle sandbox is paused", func() bool { return a.Status().Sandboxes[proto.StatePaused] == 1 })
	l := s.load(a.URL, id)
	for range 2 {
		l.goesOn()
		a = s.replace(a)
		l.goesOn()
		exec(a, id, "kill -0 $(cat /pid)")
	}
	l.stop()
	if got := exec(a, idle, "cat /note"); got != "kept\n" {
		t.Errorf("the sandbox that was paused has %q", got)
	}
	// They end with a server that just stops.
	if err := errors.Join(a.Close()); err != nil {
		t.Fatal(err)
	}
	left, err := filepath.Glob(filepath.Join(s.cfg.DataDir, "running", "*"))
	if err != nil || len(left) != 0 {
		t.Errorf("records of containers that ended: %v, %v", left, err)
	}
}

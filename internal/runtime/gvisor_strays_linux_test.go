//go:build linux

package runtime

import (
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A runsc create that was cut leaves its sentry and gofer, which runsc delete
// doesn't know of. They go by the overlay of their sandbox, and only they.
func TestKillStrays(t *testing.T) {
	dir := t.TempDir()
	mine, other := filepath.Join(dir, "sb-a", "overlay"), filepath.Join(dir, "sb-ab", "overlay")
	start := func(overlay string) *exec.Cmd {
		t.Helper()
		// sh stays, with the flags of runsc in its arguments, as boot and gofer have them.
		cmd := exec.Command("sh", "-c", "sleep 60; :", "runsc", "--overlay2=root:dir="+overlay+",size=1024m", "boot")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd
	}
	boot, gofer, theirs := start(mine), start(mine), start(other)
	ended := func(cmd *exec.Cmd) chan error {
		c := make(chan error, 1)
		go func() { c <- cmd.Wait() }()
		return c
	}
	bootEnded, goferEnded := ended(boot), ended(gofer)

	if err := killStrays(mine, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]chan error{"boot": bootEnded, "gofer": goferEnded} {
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Errorf("%s still runs", name)
		}
	}
	if err := theirs.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("that of another sandbox was ended: %v", err)
	}
	if err := killStrays(filepath.Join(dir, "none"), time.Second); err != nil {
		t.Errorf("with nothing to end: %v", err)
	}
}

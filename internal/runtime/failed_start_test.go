package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A start that fails and can't be cleaned up may leave something running. The
// runtime still knows it: Destroy and Close try again, and don't answer that
// there is no such sandbox.

func TestGVisorFailedStartCanBeDestroyed(t *testing.T) {
	for name, finish := range map[string]func(*GVisor) error{
		"destroy": func(g *GVisor) error { return g.Destroy(t.Context(), "sb1") },
		"close":   (*GVisor).Close,
	} {
		t.Run(name, func(t *testing.T) {
			broken := true
			g, ran := ctxGVisor(t, func(cmd string) error {
				if broken && (cmd == "start" || cmd == "delete") {
					return errors.New("runsc failed")
				}
				return nil
			})
			if _, err := g.Create(t.Context(), Spec{ID: "sb1"}); err == nil {
				t.Fatal("created")
			}
			if err := finish(g); err == nil || errors.Is(err, ErrNotFound) {
				t.Errorf("while runsc still fails: %v", err)
			}
			broken = false
			*ran = nil
			if err := finish(g); err != nil {
				t.Errorf("the retry: %v", err)
			}
			if !slices.Contains(*ran, "delete") {
				t.Errorf("container left behind: runsc ran only %v", *ran)
			}
			wantNoEntries(t, g.DataDir)
		})
	}
}

func TestFirecrackerFailedStartCanBeDestroyed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	f, _ := fakeFirecracker(t)
	stuck := filepath.Join(f.DataDir, "sb1", "stuck")
	f.StartVMM = func(context.Context, string, string, []string) (Process, error) {
		if err := os.MkdirAll(filepath.Join(stuck, "x"), 0o755); err != nil {
			t.Error(err)
		}
		return nil, errors.Join(errors.New("no VMM"), os.Chmod(stuck, 0o500))
	}
	t.Cleanup(func() { os.Chmod(stuck, 0o700) })
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err == nil {
		t.Fatal("created")
	}
	if err := f.Destroy(t.Context(), "sb1"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("destroy with files it cannot delete: %v", err)
	}
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), "sb1"); err != nil {
		t.Errorf("second destroy: %v", err)
	}
	wantNoEntries(t, f.DataDir)
}

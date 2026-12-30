//go:build linux

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// TestRealGVisorSavesAFullSandbox: a snapshot of a guest that left no room in the
// memory limit doesn't end the sandbox, and the limit is the old one after it.
func TestRealGVisorSavesAFullSandbox(t *testing.T) {
	g := realGVisor(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "gvfull", MemoryMiB: 256, DiskMiB: 1100}
	limits := func(when string) {
		t.Helper()
		for name, want := range map[string]string{"memory.max": fmt.Sprint(effectiveMemoryLimitBytes(spec)), "memory.high": "max"} {
			if b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", spec.ID, name)); err != nil || strings.TrimSpace(string(b)) != want {
				t.Errorf("%s: %s is %q, want %s (%v)", when, name, b, want, err)
			}
		}
	}
	alive := func(when string) {
		t.Helper()
		if r := realShell(t, realGuest(t, g, spec.ID), "pgrep -c perl"); r.Stdout != "1\n" {
			t.Fatalf("%s: %+v", when, r)
		}
		limits(when)
	}
	if _, err := g.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	// Random, because runsc leaves out pages of zeros. The limit is 320 MiB, with
	// the sentry in it.
	if r := realShell(t, realGuest(t, g, spec.ID), `nohup perl -e 'open(F, "/dev/urandom"); for (1..285) { sysread(F, my $b, 1 << 20); push @a, $b } open(R, ">/run/full"); close R; sleep 1000' >/dev/null 2>&1 &
for i in $(seq 200); do [ ! -e /run/full ] || exit 0; sleep 0.1; done; exit 1`); r.ExitCode != 0 {
		t.Fatalf("fill the memory: %+v", r)
	}
	for i := range 3 {
		step(t, "named snapshot", func() error {
			_, err := g.Save(t.Context(), spec.ID, store, "snapshots/a/", SaveOptions{})
			return saveError(g, spec.ID, err)
		})
		alive(fmt.Sprintf("after named snapshot %d", i))
		step(t, "fork", func() error {
			_, err := g.Snapshot(t.Context(), spec.ID, store, "sandboxes/b/fork/")
			return saveError(g, spec.ID, err)
		})
		alive(fmt.Sprintf("after fork %d", i))
	}
	// As the node hibernates it.
	if err := g.Pause(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	var m *snapshot.Manifest
	step(t, "hibernate", func() (err error) {
		m, err = g.Snapshot(t.Context(), spec.ID, store, "sandboxes/gvfull/hibernate/")
		return saveError(g, spec.ID, err)
	})
	limits("hibernating")
	if err := g.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	step(t, "wake", func() error {
		_, err := g.Restore(t.Context(), spec, store, m)
		return err
	})
	alive("after the wake")
}

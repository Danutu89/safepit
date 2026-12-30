//go:build linux

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// TestRealGVisorSavesAFullSandbox: a snapshot of a guest that left no room in the
// memory limit doesn't end the sandbox, and the limit is the old one after it. Nor
// does a hibernation, and a guest with a little room left also wakes.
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
		r, err := realGuest(t, g, spec.ID).Exec(t.Context(), proto.ExecRequest{Shell: "pgrep -c perl", Cwd: "/"})
		if err != nil || r.Stdout != "1\n" {
			t.Fatalf("%s: %+v, %v", when, r, saveError(g, spec.ID, err))
		}
		limits(when)
	}
	full := func(mib int) {
		t.Helper()
		if _, err := g.Create(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		// Random, because runsc leaves out pages of zeros.
		if r := realShell(t, realGuest(t, g, spec.ID), fmt.Sprintf(`nohup perl -e 'open(F, "/dev/urandom"); for (1..%d) { sysread(F, my $b, 1 << 20); push @a, $b } open(R, ">/run/full"); close R; sleep 1000' >/dev/null 2>&1 &
for i in $(seq 200); do [ ! -e /run/full ] || exit 0; sleep 0.1; done; exit 1`, mib)); r.ExitCode != 0 {
			t.Fatalf("fill the memory: %+v", r)
		}
	}
	// The limit is 320 MiB. This guest and its sentry use 305-315 of them, so there
	// is no save without a higher one.
	full(285)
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
	if err := g.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}

	// A wake has the normal limit only. The sentry takes 27-29 MiB next to the
	// guest's memory on amd64, and now and then 8 MiB more: with 270 MiB that is 307
	// at most. With 285 it is over 320, and such a guest may end after its wake.
	full(270)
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

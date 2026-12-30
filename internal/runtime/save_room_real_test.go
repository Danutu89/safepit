//go:build linux

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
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
		b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", spec.ID, "cgroup.procs"))
		if err != nil {
			t.Error(err)
		}
		own, _ := os.ReadFile("/proc/self/oom_score_adj")
		for _, pid := range strings.Fields(string(b)) {
			if b, err := os.ReadFile(filepath.Join("/proc", pid, "oom_score_adj")); err == nil && string(b) != string(own) {
				t.Errorf("%s: oom_score_adj of process %s is %q, want %q", when, pid, b, own)
				break
			}
		}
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
	if _, err := g.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	// Random, because runsc leaves out pages of zeros. The limit is 320 MiB. On amd64
	// the sentry takes 25 of them next to the guest's memory, about 5 more after a few
	// saves, and now and then 8 more at once. So with 277 all of it fits, also after a
	// wake, which gets no higher limit, but there is no room for a save. Not more than
	// that: with 285 a sandbox ended after its seventh save in one of three runs.
	if r := realShell(t, realGuest(t, g, spec.ID), `nohup perl -e 'open(F, "/dev/urandom"); for (1..277) { sysread(F, my $b, 1 << 20); push @a, $b } open(R, ">/run/full"); close R; sleep 1000' >/dev/null 2>&1 &
for i in $(seq 200); do [ ! -e /run/full ] || exit 0; sleep 0.1; done; exit 1`); r.ExitCode != 0 {
		t.Fatalf("fill the memory: %+v", r)
	}
	for i := range 2 {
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
	// On a fast disk a save may also work without a higher limit. Then this shows
	// that it had one.
	if b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", spec.ID, "memory.peak")); err == nil {
		if peak, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err != nil || peak <= effectiveMemoryLimitBytes(spec) {
			t.Errorf("the saves took no more than the limit: memory.peak %q, %v", b, err)
		}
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

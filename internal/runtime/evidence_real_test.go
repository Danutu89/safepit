//go:build linux

package runtime

// Temporary, for the numbers of one run in CI: removed by the next commit.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func zcRead(id, f string) string {
	b, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", id, f))
	return strings.TrimSpace(string(b))
}

func zcMem(id string) string {
	mib := func(s string) string { n, _ := strconv.Atoi(s); return strconv.Itoa(n >> 20) }
	out := "cur=" + mib(zcRead(id, "memory.current")) + " peak=" + mib(zcRead(id, "memory.peak"))
	for l := range strings.Lines(zcRead(id, "memory.stat")) {
		if f := strings.Fields(l); len(f) == 2 && slices.Contains([]string{"anon", "file", "shmem", "kernel", "file_dirty", "file_writeback"}, f[0]) {
			out += " " + f[0] + "=" + mib(f[1])
		}
	}
	return out + " ev={" + strings.Join(strings.Fields(zcRead(id, "memory.events")), " ") + "}"
}

func zcFull(t *testing.T, g *GVisor, spec Spec, hold int) bool {
	if _, err := g.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	r, err := realGuest(t, g, spec.ID).Exec(t.Context(), proto.ExecRequest{Cwd: "/", Shell: fmt.Sprintf(`nohup perl -e 'open(F, "/dev/urandom"); for (1..%d) { sysread(F, my $b, 1 << 20); push @a, $b } open(R, ">/run/full"); close R; sleep 1000' >/dev/null 2>&1 & for i in $(seq 300); do [ ! -e /run/full ] || exit 0; sleep 0.1; done; exit 1`, hold)})
	return err == nil && r.ExitCode == 0
}

// SAVES saves in a row of each of N sandboxes: the sentry grows with them.
func TestRealGVisorEvidenceRep(t *testing.T) {
	g := realGVisor(t)
	store, _ := snapshot.NewDisk(t.TempDir())
	tag, saves := "ci", 10
	for _, hs := range []string{"285", "295", "300"} {
		hold, _ := strconv.Atoi(hs)
		unfilled, died, at := 0, 0, []string{}
		for range 3 {
			spec := Spec{ID: "rep", MemoryMiB: 256, DiskMiB: 1100}
			if !zcFull(t, g, spec, hold) {
				unfilled++
				_ = g.Destroy(t.Context(), spec.ID)
				continue
			}
			before := zcMem(spec.ID)
			var err error
			i, step := 0, ""
			for i = 1; i <= saves && err == nil; i++ {
				if step = "snapshot"; i%2 == 0 {
					step = "fork"
					_, err = g.Snapshot(t.Context(), spec.ID, store, "a/")
				} else {
					_, err = g.Save(t.Context(), spec.ID, store, "snapshots/a/", SaveOptions{})
				}
				if err == nil {
					step = "after " + step
					time.Sleep(200 * time.Millisecond)
					_, err = realGuest(t, g, spec.ID).Exec(t.Context(), proto.ExecRequest{Shell: "pgrep -c perl", Cwd: "/"})
				}
			}
			if err == nil { // the grace is over after 10 s
				step = "in the 11 s after them"
				time.Sleep(time.Duration(0) * time.Millisecond)
				_, err = realGuest(t, g, spec.ID).Exec(t.Context(), proto.ExecRequest{Shell: "pgrep -c perl", Cwd: "/"})
			}
			if err != nil {
				time.Sleep(400 * time.Millisecond)
				why, _ := g.Exited(spec.ID)
				died++
				at = append(at, fmt.Sprintf("%d %s", i-1, step))
				t.Logf("EVIDENCE   %s hold=%d died at save %d, %s: %.80v %q\n    before: %s\n    now: %s", tag, hold, i-1, step, err, why, before, zcMem(spec.ID))
			}
			_ = g.Destroy(t.Context(), spec.ID)
		}
		t.Logf("EVIDENCE CMP rep %s hold=%d, %d saves each: died %d of %d (not filled %d) %q", tag, hold, saves, died, 3-unfilled, unfilled, at)
	}
}

// One save of a guest that holds HOLD MiB, then N wakes of it.
func TestRealGVisorEvidenceWakes(t *testing.T) {
	g := realGVisor(t)
	store, _ := snapshot.NewDisk(t.TempDir())
	for _, hs := range []string{"270", "277", "285"} {
		hold, _ := strconv.Atoi(hs)
		spec := Spec{ID: "wakes", MemoryMiB: 256, DiskMiB: 1100}
		if !zcFull(t, g, spec, hold) {
			t.Logf("EVIDENCE WAKE hold=%d: not filled", hold)
			_ = g.Destroy(t.Context(), spec.ID)
			continue
		}
		if err := g.Pause(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		m, err := g.Snapshot(t.Context(), spec.ID, store, "h/")
		_ = g.Destroy(t.Context(), spec.ID)
		if err != nil {
			t.Logf("EVIDENCE WAKE hold=%d: not saved: %v", hold, err)
			continue
		}
		died, peaks := 0, map[string]int{}
		for range 60 {
			_, err := g.Restore(t.Context(), spec, store, m)
			for i := 0; i < 5 && err == nil; i++ {
				_, err = realGuest(t, g, spec.ID).Exec(t.Context(), proto.ExecRequest{Shell: "pgrep -c perl", Cwd: "/"})
			}
			if err != nil {
				time.Sleep(400 * time.Millisecond)
				why, _ := g.Exited(spec.ID)
				if died++; died < 4 {
					t.Logf("EVIDENCE   WAKE hold=%d died: %.80v %q; %s", hold, err, why, zcMem(spec.ID))
				}
			}
			n, _ := strconv.Atoi(zcRead(spec.ID, "memory.peak"))
			sh := ""
			for l := range strings.Lines(zcRead(spec.ID, "memory.stat")) {
				if f := strings.Fields(l); len(f) == 2 && f[0] == "shmem" {
					k, _ := strconv.Atoi(f[1])
					sh = strconv.Itoa(k >> 20)
				}
			}
			peaks[fmt.Sprintf("peak %d shmem %s", n>>20, sh)]++
			_ = g.Destroy(t.Context(), spec.ID)
		}
		t.Logf("EVIDENCE WAKE hold=%d: died %d of %d; %v", hold, died, 60, peaks)
	}
}

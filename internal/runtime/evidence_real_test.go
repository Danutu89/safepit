//go:build linux

package runtime

import (
	"context"
	"fmt"
	"io"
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

func tarReader(dir string) *io.PipeReader {
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTar(pw, dir)) }()
	return pr
}

// Temporary, for the numbers of one run in CI: removed by the next commit.

func evMemory(id string) string {
	rd := func(f string) string {
		b, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", id, f))
		return strings.TrimSpace(string(b))
	}
	mib := func(s string) string { n, _ := strconv.Atoi(s); return strconv.Itoa(n >> 20) }
	out := "cur=" + mib(rd("memory.current")) + " peak=" + mib(rd("memory.peak"))
	for l := range strings.Lines(rd("memory.stat")) {
		if f := strings.Fields(l); len(f) == 2 && slices.Contains([]string{"anon", "file", "shmem", "kernel", "file_dirty", "file_writeback", "inactive_file", "active_file"}, f[0]) {
			out += " " + f[0] + "=" + mib(f[1])
		}
	}
	return out + " ev={" + strings.Join(strings.Fields(rd("memory.events")), " ") + "}"
}

func evFill(t *testing.T, g *GVisor, id string, hold int) error {
	r, err := realGuest(t, g, id).Exec(t.Context(), proto.ExecRequest{Cwd: "/", Shell: fmt.Sprintf(`nohup perl -e 'open(F, "/dev/urandom"); for (1..%d) { sysread(F, my $b, 1 << 20); push @a, $b } open(R, ">/run/full"); close R; sleep 1000' >/dev/null 2>&1 & for i in $(seq 200); do [ ! -e /run/full ] || exit 0; sleep 0.1; done; exit 1`, hold)})
	if err == nil && r.ExitCode != 0 {
		err = fmt.Errorf("exit %d", r.ExitCode)
	}
	return err
}

func TestRealGVisorEvidenceWake(t *testing.T) {
	g := realGVisor(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, hold := range []int{200, 240, 260, 270, 285} {
		for _, saves := range []int{0, 4} {
			spec := Spec{ID: fmt.Sprintf("wake%dx%d", hold, saves), MemoryMiB: 256, DiskMiB: 1100}
			if _, err := g.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			if err := evFill(t, g, spec.ID, hold); err != nil {
				t.Logf("hold %d: died as it filled: %v; %s", hold, err, evMemory(spec.ID))
				_ = g.Destroy(t.Context(), spec.ID)
				continue
			}
			t.Logf("hold %d saves %d: full:  %s", hold, saves, evMemory(spec.ID))
			for range saves {
				if _, err := g.Snapshot(t.Context(), spec.ID, store, "a/"); err != nil {
					t.Logf("hold %d: %v", hold, saveError(g, spec.ID, err))
				}
			}
			if err := g.Pause(t.Context(), spec.ID); err != nil {
				t.Logf("hold %d: pause: %v", hold, saveError(g, spec.ID, err))
				_ = g.Destroy(t.Context(), spec.ID)
				continue
			}
			m, err := g.Snapshot(t.Context(), spec.ID, store, "h/")
			t.Logf("hold %d saves %d: saved: %s", hold, saves, evMemory(spec.ID))
			_ = g.Destroy(t.Context(), spec.ID)
			if err != nil {
				t.Logf("hold %d: %v", hold, err)
				continue
			}
			died := 0
			const wakes = 4
			for i := range wakes {
				var log []string
				stop, done, t0 := make(chan struct{}), make(chan struct{}), time.Now()
				go func() {
					defer close(done)
					for last := ""; ; time.Sleep(4 * time.Millisecond) {
						select {
						case <-stop:
							return
						default:
						}
						if s := evMemory(spec.ID); s != last && !strings.HasPrefix(s, "cur=0") {
							log, last = append(log, fmt.Sprintf("%4dms %s", time.Since(t0).Milliseconds(), s)), s
						}
					}
				}()
				_, err := g.Restore(t.Context(), spec, store, m)
				wake := time.Since(t0)
				if err == nil {
					c := realGuest(t, g, spec.ID)
					for range 10 {
						if _, err = c.Exec(t.Context(), proto.ExecRequest{Shell: "pgrep -c perl", Cwd: "/"}); err != nil {
							break
						}
						time.Sleep(30 * time.Millisecond)
					}
				}
				at := time.Since(t0)
				if err != nil {
					died++
					err = saveError(g, spec.ID, err)
				}
				close(stop)
				<-done
				t.Logf("hold %d saves %d wake %d: restore %dms, until %dms: %v; %s", hold, saves, i, wake.Milliseconds(), at.Milliseconds(), err, evMemory(spec.ID))
				if err != nil && died == 1 || i == 0 && hold == 260 {
					for _, l := range log[max(0, len(log)-24):] {
						t.Log("    ", l)
					}
				}
				_ = g.Destroy(t.Context(), spec.ID)
			}
			t.Logf("EVIDENCE wake hold=%d saves=%d: died %d of %d", hold, saves, died, wakes)
		}
	}
}

// How long the guest stands still, as it sees it, with this change and in the
// way of before it.
func TestRealGVisorEvidenceStill(t *testing.T) {
	g := realGVisor(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	before := func(in *gvInst, pause bool) error {
		dir, err := os.MkdirTemp(in.dir, "before-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		ctx := context.Background()
		ckpt := in.args("checkpoint", "--leave-running", "--image-path", filepath.Join(dir, "checkpoint"), in.id)
		if !pause {
			if err := g.run(ctx, ckpt...); err != nil {
				return err
			}
		} else {
			for _, a := range [][]string{in.args("pause", in.id), in.args("tar", "rootfs-upper", "--file", filepath.Join(dir, "upper"), in.id), ckpt, in.args("resume", in.id)} {
				if err := g.run(ctx, a...); err != nil {
					return err
				}
			}
		}
		_, err = store.Put(ctx, "before/checkpoint.tar", tarReader(filepath.Join(dir, "checkpoint")))
		return err
	}
	for _, hold := range []int{60, 100, 150, 200, 285} {
		for _, op := range []string{"fork before", "fork", "snapshot before", "snapshot"} {
			spec := Spec{ID: "still", MemoryMiB: 256, DiskMiB: 1100}
			var still, all []int
			lost := 0
			const rounds = 5
			for range rounds {
				if _, err := g.Create(t.Context(), spec); err != nil {
					t.Fatal(err)
				}
				in, _ := g.get(spec.ID)
				c := realGuest(t, g, spec.ID)
				if err := evFill(t, g, spec.ID, hold); err != nil {
					t.Fatal(err)
				}
				// The longest gap between two looks at the clock.
				realShell(t, c, `nohup perl -MTime::HiRes=time,sleep -e '$l = time; while (!-e "/run/stop") { sleep 0.002; $n = time; $m = $n - $l if $n - $l > $m; $l = $n } open(G, ">/run/gap"); printf G "%d", $m * 1000; close G; rename "/run/gap", "/run/still"' >/dev/null 2>&1 & sleep 0.2`)
				t0 := time.Now()
				var err error
				switch op {
				case "fork before":
					err = before(in, false)
				case "snapshot before":
					err = before(in, true)
				case "fork":
					_, err = g.Snapshot(t.Context(), spec.ID, store, "a/")
				case "snapshot":
					_, err = g.Save(t.Context(), spec.ID, store, "snapshots/a/", SaveOptions{})
				}
				ms := int(time.Since(t0).Milliseconds())
				if err == nil {
					var r proto.ExecResult
					if r, err = c.Exec(t.Context(), proto.ExecRequest{Cwd: "/", Shell: "touch /run/stop; for i in $(seq 100); do [ ! -e /run/still ] || break; sleep 0.02; done; cat /run/still"}); err == nil {
						n, perr := strconv.Atoi(r.Stdout)
						if perr != nil {
							t.Fatalf("%+v", r)
						}
						still, all = append(still, n), append(all, ms)
					}
				}
				if err != nil {
					lost++
				}
				_ = g.Destroy(t.Context(), spec.ID)
			}
			slices.Sort(still)
			slices.Sort(all)
			t.Logf("EVIDENCE still hold=%d %-15s: lost %d of %d; stands still ms %v; in all ms %v", hold, op, lost, rounds, still, all)
		}
	}
}

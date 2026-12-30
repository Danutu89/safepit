package runtime

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// putCounter counts what a runtime writes to the snapshot store.
type putCounter struct {
	*snapshot.Disk
	puts, bytes atomic.Int64
}

func (s *putCounter) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	n, err := s.Disk.Put(ctx, key, r)
	s.puts.Add(1)
	s.bytes.Add(n)
	return n, err
}

func newPutCounter(t *testing.T, dir string) *putCounter {
	t.Helper()
	d, err := snapshot.NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	return &putCounter{Disk: d}
}

// The budgets below are ceilings on what an operation does, not on how long it
// takes: lower them when it does less, and raise one only with the reason why.

// Every runsc command is a process that starts, loads its state and takes the
// container's lock: 5 to 15 ms, most of what pausing or creating costs.
func TestGVisorProcessBudget(t *testing.T) {
	base := shortTempDir(t, "spgv-")
	if err := os.MkdirAll(filepath.Join(base, "templates", "base", "rootfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunsc{onRun: func(args ...string) error {
		startFakeAgent(t, args)
		return nil
	}}
	g := &GVisor{
		Runsc:        "/usr/bin/runsc",
		DataDir:      filepath.Join(base, "containers"),
		TemplatesDir: filepath.Join(base, "templates"),
		Run:          runner.run,
	}
	ctx, st := t.Context(), newPutCounter(t, filepath.Join(base, "snapshots"))
	var m *snapshot.Manifest
	for _, op := range []struct {
		name   string
		budget int
		run    func() error
	}{
		{"create", 2, func() error { _, err := g.Create(ctx, Spec{ID: "sb1", Template: "base"}); return err }},
		{"pause", 1, func() error { return g.Pause(ctx, "sb1") }},
		{"resume", 1, func() error { return g.Resume(ctx, "sb1") }},
		// The guest stands still around the checkpoint: runsc lets it go on before
		// its memory limit is back, see saveRoom.
		{"snapshot", 3, func() (err error) { m, err = g.Snapshot(ctx, "sb1", st, "snap/1"); return err }},
		{"restore", 1, func() error { _, err := g.Restore(ctx, Spec{ID: "sb2", Template: "base"}, st, m); return err }},
		{"destroy", 2, func() error { return g.Destroy(ctx, "sb1") }},
	} {
		runner.take()
		if err := op.run(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		calls := runner.take()
		t.Logf("%-8s %d runsc", op.name, len(calls))
		if len(calls) > op.budget {
			t.Errorf("%s runs runsc %d times, more than its budget of %d: %q", op.name, len(calls), op.budget, calls)
		}
	}
	// A hibernation finds it paused.
	if err := g.Pause(ctx, "sb2"); err != nil {
		t.Fatal(err)
	}
	runner.take()
	if _, err := g.Snapshot(ctx, "sb2", newPutCounter(t, filepath.Join(base, "hibernated")), "snap/2"); err != nil {
		t.Fatal(err)
	}
	if calls := runner.take(); len(calls) > 1 {
		t.Errorf("the snapshot of a paused sandbox runs runsc %d times, more than its budget of 1: %q", len(calls), calls)
	}
	if n := st.puts.Load(); n > 2 { // the checkpoint and the manifest
		t.Errorf("a snapshot is %d blobs, more than its budget of 2", n)
	}
}

func TestFirecrackerBudget(t *testing.T) {
	const disk = 4 // MiB, and almost all of it was never written: a snapshot stores it anyway
	f, ctl := fakeFirecracker(t)
	if err := os.Truncate(filepath.Join(f.TemplatesDir, "base", "rootfs.ext4"), disk<<20); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int64
	ctl.guest = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) })
	// Beside the VMs: a hibernation makes no copy only on one file system.
	ctx, st := t.Context(), newPutCounter(t, filepath.Join(filepath.Dir(f.DataDir), "snapshots"))
	var m *snapshot.Manifest
	for _, op := range []struct {
		name       string
		api, guest int64 // requests to the VMM and to the guest
		puts       int64
		bytes      int64 // to the snapshot store
		run        func() error
	}{
		{"create", 5, 1, 0, 0, func() error { _, err := f.Create(ctx, Spec{ID: "sb1", Template: "base", DiskMiB: disk}); return err }},
		{"pause", 1, 0, 0, 0, func() error { return f.Pause(ctx, "sb1") }},
		{"resume", 1, 0, 0, 0, func() error { return f.Resume(ctx, "sb1") }},
		{"snapshot", 3, 0, 4, disk<<20 + 1024, func() (err error) { m, err = f.Snapshot(ctx, "sb1", st, "snap/1"); return err }},
		{"restore", 1, 1, 0, 0, func() error {
			_, err := f.Restore(ctx, Spec{ID: "sb2", Template: "base", DiskMiB: disk}, st, m)
			return err
		}},
		// Pause, snapshot, resume and load: nothing passes through the store.
		{"fork", 4, 1, 0, 0, func() error {
			_, err := f.Fork(ctx, "sb1", Spec{ID: "sb3", Template: "base", DiskMiB: disk}, func() {})
			return err
		}},
		// Pause and snapshot; the store takes the files the VMM wrote and the
		// disk without a copy, and only the manifest is written.
		{"hibernate", 3, 0, 1, 1024, func() (err error) { m, err = f.Hibernate(ctx, "sb1", st, "hibernate/"); return err }},
		{"destroy", 0, 0, 0, 0, func() error { return f.Destroy(ctx, "sb1") }},
		// Load, then resume once the load went well; the disk is taken back.
		{"wake", 2, 1, 0, 0, func() error {
			_, err := f.Wake(ctx, Spec{ID: "sb1", Template: "base", DiskMiB: disk}, st, m)
			return err
		}},
		{"destroy", 0, 0, 0, 0, func() error { return f.Destroy(ctx, "sb1") }},
	} {
		ctl.takeCalls()
		asked.Store(0)
		st.puts.Store(0)
		st.bytes.Store(0)
		if err := op.run(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		var calls []string
		for _, c := range ctl.takeCalls() {
			calls = append(calls, c.Method+" "+c.Path)
		}
		api, guest, puts, bytes := int64(len(calls)), asked.Load(), st.puts.Load(), st.bytes.Load()
		t.Logf("%-8s %d to the VMM, %d to the guest, %d blobs of %d bytes", op.name, api, guest, puts, bytes)
		if api > op.api {
			t.Errorf("%s asks the VMM %d times, more than its budget of %d: %s", op.name, api, op.api, strings.Join(calls, ", "))
		}
		if guest > op.guest {
			t.Errorf("%s asks a guest that is ready %d times, more than its budget of %d", op.name, guest, op.guest)
		}
		if puts > op.puts || bytes > op.bytes {
			t.Errorf("%s stores %d blobs of %d bytes, more than its budget of %d of %d", op.name, puts, bytes, op.puts, op.bytes)
		}
	}
}

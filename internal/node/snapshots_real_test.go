//go:build linux

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func TestRealGVisorNamedSnapshots(t *testing.T) {
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	n := gvisorNode(t, t.TempDir(), templates)
	n.cfg.Runtime = roomyGVisor{n.cfg.Runtime.(*runtime.GVisor)}
	namedSnapshots(t, n)
}

// It needs what TestRealFirecrackerLifecycle of internal/runtime does.
func TestRealFirecrackerNamedSnapshots(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	dir := shortTempDir(t)
	for _, name := range []string{"vmlinux", "templates"} {
		if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := runtime.Open("firecracker", dir, runtime.Options{})
	if err != nil {
		t.Fatal(err)
	}
	namedSnapshots(t, realNode(t, dir, roomyFirecracker{rt.(*runtime.Firecracker)}))
}

// The room that a node wants to have left is for the sandboxes of a server; the
// ones here are small, and so may be the disk of who runs the tests.
type (
	roomyGVisor      struct{ *runtime.GVisor }
	roomyFirecracker struct{ *runtime.Firecracker }
)

func (roomyGVisor) Room() (runtime.Room, error) {
	return runtime.Room{DiskBytes: 1 << 40, MemoryBytes: -1}, nil
}
func (roomyFirecracker) Room() (runtime.Room, error) {
	return runtime.Room{DiskBytes: 1 << 40, MemoryBytes: -1}, nil
}

// namedSnapshots takes a sandbox with a running program through all that a named
// snapshot is for.
func namedSnapshots(t *testing.T, n *Node) {
	ctx := t.Context()
	defer n.Close()
	n.cfg.IdleTimeout, n.cfg.HibernateAfter = 0, 0
	run := func(id, script string) string {
		t.Helper()
		e, err := n.acquire(ctx, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		r, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: script, Cwd: "/"})
		if err != nil {
			t.Fatalf("%s: %s: %v", id, script, err)
		}
		return strings.TrimSpace(r.Stdout + r.Stderr)
	}
	// The program is found by its counter: ps may not be there.
	const (
		start  = `echo one > /workspace/f; (while :; do echo $SAFEPIT_SANDBOX_ID > /tmp/alive; sleep 0.05; done) >/dev/null 2>&1 & sleep 0.2`
		change = `echo two > /workspace/f; echo new > /workspace/g`
		files  = `cat /workspace/f; ls /workspace/g 2>/dev/null || echo no g`
		alive  = `rm -f /tmp/alive; sleep 1; [ -e /tmp/alive ] && echo runs || echo stopped`
		name   = `echo $SAFEPIT_SANDBOX_ID $K`
	)
	check := func(id, when, program, env string) {
		t.Helper()
		if got := run(id, files); got != "one\nno g" {
			t.Errorf("%s: files: %q", when, got)
		}
		if got := run(id, alive); got != program {
			t.Errorf("%s: the program %s, want %s", when, got, program)
		}
		if got := run(id, name); got != id+" "+env {
			t.Errorf("%s: environment: %q", when, got)
		}
	}
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "named", MemoryMiB: 256, DiskMiB: 1024, Env: map[string]string{"K": "v"}}); err != nil {
		t.Fatal(err)
	}
	e, err := n.acquire(ctx, "named")
	if err != nil {
		t.Fatal(err)
	}
	disk := e.spec.Size().DiskMiB // more than was asked for, if the image is bigger
	run("named", start)
	for _, s := range []struct {
		id    string
		files bool
	}{{"whole", false}, {"files", true}} {
		got, err := n.SaveSnapshot(ctx, "named", proto.NodeSaveRequest{SnapshotID: s.id, RootOnly: s.files})
		if err != nil {
			t.Fatal(err)
		}
		if got.SizeBytes == 0 || got.MemoryMiB != 256 || got.DiskMiB != disk {
			t.Errorf("%+v, want a disk of %d MiB", got, disk)
		}
		l, err := n.SnapshotFiles(ctx, s.id, "/workspace")
		if err != nil || len(l) != 1 || l[0].Name != "f" || l[0].Size != 4 {
			t.Errorf("%s: files: %+v %v", s.id, l, err)
		}
	}
	check("named", "after the saves", "runs", "v")
	for _, snap := range []string{"whole", "files", "whole"} {
		run("named", change)
		if _, err := n.RestoreInPlace(ctx, "named", snap); err != nil {
			t.Fatalf("restore %s: %v", snap, err)
		}
		check("named", "restored to "+snap, map[string]string{"whole": "runs", "files": "stopped"}[snap], "v")
	}
	if _, err := n.CreateFromSnapshot(ctx, "whole", proto.NodeCreateRequest{ID: "fromwhole", Env: map[string]string{"K": "w"}}); err != nil {
		t.Fatal(err)
	}
	check("fromwhole", "created from whole", "runs", "w")
	if _, err := n.CreateFromSnapshot(ctx, "files", proto.NodeCreateRequest{ID: "fromfiles", MemoryMiB: 128, Env: map[string]string{"K": "x"}}); err != nil {
		t.Fatal(err)
	}
	check("fromfiles", "created from files", "stopped", "x")

	forks, err := n.ForkMany(ctx, "named", forkRequests("fork1", "fork2", "fork3"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range forks {
		check(f.ID, "forked", "runs", "v")
		seen[run(f.ID, "cat /proc/sys/kernel/random/uuid")] = true
		run(f.ID, "echo "+f.ID+" > /workspace/f")
	}
	if len(seen) != 3 {
		t.Errorf("the forks have the same random numbers: %v", seen)
	}
	check("named", "after the forks changed their files", "runs", "v")
	if got := run("fork2", "cat /workspace/f"); got != "fork2" {
		t.Errorf("fork2 has the file of another: %q", got)
	}
	for _, id := range []string{"whole", "files"} {
		if err := n.DeleteSnapshotPrefix(ctx, snapshot.NamedPrefix(id)); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := n.cfg.Snapshots.List(ctx, "snapshots/"); err != nil || len(left) > 0 {
		t.Errorf("the deleted snapshots left %+v, %v", left, err)
	}
}

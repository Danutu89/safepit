//go:build linux

package node

import (
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// TestRealFirecrackerVolume has a volume outlive its microVMs: a delete right
// after a write, a rebuild, a restart, and a bigger size. It needs what
// TestRealFirecrackerResize does.
func TestRealFirecrackerVolume(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	if _, err := exec.LookPath("jailer"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs root and the jailer in PATH")
	}
	for name, opts := range map[string]runtime.Options{"jailer": {}, "plain": {NoJailer: true}} {
		t.Run(name, func(t *testing.T) {
			dir := shortTempDir(t)
			for _, name := range []string{"vmlinux", "templates"} {
				if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			rt, err := runtime.Open("firecracker", dir, opts)
			if err != nil {
				t.Fatal(err)
			}
			n := New(Config{ID: "n1", Runtime: rt, StateDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			defer n.Close()
			testRealVolume(t, n, filepath.Join(dir, "vms", ".volumes", "vol1.ext4"))
		})
	}
}

func testRealVolume(t *testing.T, n *Node, image string) {
	ctx := t.Context()
	if err := n.CreateVolume(ctx, proto.NodeVolumeRequest{ID: "vol1", SizeMiB: 128}); err != nil {
		t.Fatal(err)
	}
	create := func(id string) error {
		_, err := n.Create(ctx, proto.NodeCreateRequest{ID: id, VCPUs: 1, MemoryMiB: 256, DiskMiB: 2048, Volumes: []proto.VolumeMount{{Volume: "vol1", Path: "/srv/data"}}})
		return err
	}
	sh := func(id, shell string) string {
		t.Helper()
		e, err := n.acquire(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		r, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: shell, Cwd: "/"})
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", shell, r, err)
		}
		return strings.TrimSpace(r.Stdout)
	}
	const (
		mounted = "awk '$2 == \"/srv/data\" {print $1, $3}' /proc/mounts"
		sum     = "sha256sum /srv/data/f | cut -d' ' -f1"
		size    = "df -kP /srv/data | awk 'NR==2 {print ($2 > 150000) ? \"big\" : \"small\"}'"
	)
	if err := create("one"); err != nil {
		t.Fatal(err)
	}
	if got := sh("one", mounted); !strings.HasPrefix(got, "/dev/vd") || !strings.HasSuffix(got, " ext4") {
		t.Fatalf("mounted: %q", got)
	}
	want := sh("one", "dd if=/dev/urandom of=/srv/data/f bs=1M count=20 2>/dev/null; "+sum)
	if err := create("two"); err == nil {
		t.Fatal("a second VM has the volume")
	}
	check := func(id, after string) {
		t.Helper()
		if got := sh(id, sum); got != want {
			t.Fatalf("after %s the file has another content", after)
		}
		if got := sh(id, mounted); got == "" {
			t.Fatalf("after %s nothing is mounted", after)
		}
		sh(id, "echo "+after+" >> /srv/data/log")
	}
	if _, err := n.Pause(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Resume(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	check("one", "pause")
	if _, err := n.Rebuild("one", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "one"); r.State != proto.RebuildDone {
		t.Fatalf("rebuild: %+v", r)
	}
	check("one", "rebuild")
	if _, err := n.Resize(ctx, "one", proto.ResizeRequest{MemoryMiB: 384, Restart: true}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "one"); r.State != proto.RebuildDone {
		t.Fatalf("restart: %+v", r)
	}
	check("one", "restart")

	// Not synced by the one who wrote it.
	if err := n.Destroy(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if err := n.GrowVolume("vol1", 256); err != nil {
		t.Fatal(err)
	}
	if err := create("two"); err != nil {
		t.Fatal(err)
	}
	check("two", "delete")
	if got := sh("two", "cat /srv/data/log"); got != "pause\nrebuild\nrestart\ndelete" {
		t.Fatalf("log: %q", got)
	}
	if got := sh("two", size); got != "big" {
		t.Fatalf("the filesystem is %s", got)
	}
	if err := n.Destroy(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	// Plain tools find nothing wrong with it. -E journal_only first: a VM that is
	// destroyed leaves a journal to replay.
	if fsck, err := exec.LookPath("e2fsck"); err == nil {
		_ = exec.Command(fsck, "-y", "-E", "journal_only", image).Run()
		if out, err := exec.Command(fsck, "-f", "-n", image).CombinedOutput(); err != nil {
			t.Fatalf("e2fsck: %v: %s", err, out)
		}
	}
	if err := n.DeleteVolume("vol1"); err != nil {
		t.Fatal(err)
	}
}

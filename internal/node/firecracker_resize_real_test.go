//go:build linux

package node

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// TestRealFirecrackerResize gives a microVM more disk while it runs, then more
// memory and CPUs and less disk with a restart. It needs what
// TestRealFirecrackerLifecycle of internal/runtime does, and e2fsprogs.
func TestRealFirecrackerResize(t *testing.T) {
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
			testRealResize(t, n)
		})
	}
}

func testRealResize(t *testing.T, n *Node) {
	ctx := t.Context()
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "size", VCPUs: 1, MemoryMiB: 128, DiskMiB: 2048}); err != nil {
		t.Fatal(err)
	}
	defer n.Destroy(ctx, "size")
	sh := func(shell string) string {
		t.Helper()
		e, err := n.acquire(ctx, "size")
		if err != nil {
			t.Fatal(err)
		}
		r, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: shell, Cwd: "/"})
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", shell, r, err)
		}
		return strings.TrimSpace(r.Stdout)
	}
	num := func(shell string) int {
		t.Helper()
		v, err := strconv.Atoi(sh(shell))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	const total = "df -kP / | awk 'NR==2 {print int($2/1024)}'"
	const sum = "sha256sum /root/data | cut -d' ' -f1"
	sh("dd if=/dev/urandom of=/root/data bs=1M count=20 2>/dev/null; sleep 4343 >/dev/null 2>&1 & echo $! > /run/pid")
	want := sh(sum)

	s, err := n.Resize(ctx, "size", proto.ResizeRequest{DiskMiB: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if s.NextSize != nil || s.Size == nil || s.Size.DiskMiB != 4096 {
		t.Fatalf("the size is %+v, next %+v", s.Size, s.NextSize)
	}
	if got := num(total); got < 3700 || got > 4096 {
		t.Fatalf("the filesystem has %d MiB of 4096", got)
	}
	sh("kill -0 $(cat /run/pid)") // the programs went on

	e, err := n.acquire(ctx, "size")
	if err != nil {
		t.Fatal(err)
	}
	used, err := n.usedDisk(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	least := leastDisk(used)
	if _, err := n.Resize(ctx, "size", proto.ResizeRequest{DiskMiB: least - 1}); err == nil || !strings.Contains(err.Error(), "its files take") {
		t.Fatalf("a disk of %d MiB for %d MiB: %v", least-1, used>>20, err)
	}
	disk := least + 64
	for i, req := range []proto.ResizeRequest{{VCPUs: 2, MemoryMiB: 256, DiskMiB: disk, Restart: true}, {MemoryMiB: 512, Restart: true}} {
		if _, err := n.Resize(ctx, "size", req); err != nil {
			t.Fatal(err)
		}
		if r := awaitRebuild(t, n, "size"); r.State != proto.RebuildDone {
			t.Fatalf("restart %d: %+v", i, r)
		}
		if got := sh(sum); got != want {
			t.Fatalf("restart %d: the file changed", i)
		}
		if got := fmt.Sprint(num("nproc")); got != "2" {
			t.Fatalf("restart %d: %s CPUs", i, got)
		}
		if got, most := num("awk '/^MemTotal/ {print int($2/1024)}' /proc/meminfo"), req.MemoryMiB; got > most || got < most*3/4 {
			t.Fatalf("restart %d: %d MiB of memory, want %d", i, got, most)
		}
		if got := num(total); got > disk || got < disk*8/10 {
			t.Fatalf("restart %d: the filesystem has %d MiB of %d", i, got, disk)
		}
		sh("dd if=/dev/zero of=/root/more bs=1M count=30 2>/dev/null && sync && rm /root/more")
	}
	// It is a sandbox like any other.
	if _, err := n.Pause(ctx, "size"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Resume(ctx, "size"); err != nil {
		t.Fatal(err)
	}
	if got := sh(sum); got != want {
		t.Fatal("after a pause the file changed")
	}
	if s, err = n.Resize(ctx, "size", proto.ResizeRequest{DiskMiB: 2048}); err != nil || s.NextSize != nil {
		t.Fatalf("%+v %v", s, err)
	}
	if got := num(total); got < 1800 {
		t.Fatalf("the filesystem has %d MiB of 2048", got)
	}
}

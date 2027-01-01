//go:build linux

package node

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// TestRealFirecrackerResizeWithoutRestart: on a node that lets sandboxes grow,
// programs go on while their sandbox gets more CPUs and memory and gives them
// back, also after it slept. Only a size beyond the limit needs a restart.
func TestRealFirecrackerResizeWithoutRestart(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	if _, err := exec.LookPath("jailer"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs root and the jailer in PATH")
	}
	dir := shortTempDir(t)
	for _, name := range []string{"vmlinux", "templates"} {
		if err := os.Symlink(src+"/"+name, dir+"/"+name); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := runtime.Open("firecracker", dir, runtime.Options{LiveMaxVCPUs: 2, LiveMaxMemoryMiB: 512})
	if err != nil {
		t.Fatal(err)
	}
	n := realNode(t, dir, rt)
	n.cfg.HibernateAfter = time.Nanosecond // the pause may take less than the millisecond of realNode
	defer n.Close()
	ctx := t.Context()
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "grow", VCPUs: 1, MemoryMiB: 256, DiskMiB: 2048}); err != nil {
		t.Fatal(err)
	}
	defer n.Destroy(ctx, "grow")
	sh := func(shell string) string {
		t.Helper()
		e, err := n.acquire(ctx, "grow")
		if err != nil {
			t.Fatal(err)
		}
		r, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: shell, Cwd: "/"})
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", shell, r, err)
		}
		return strings.TrimSpace(r.Stdout)
	}
	// size checks what the guest has, and that its program still runs.
	size := func(cpus, memMiB string) {
		t.Helper()
		got := sh("kill -0 $(cat /run/pid); nproc; awk '/^MemTotal/ {m=$2/1024; for (s=128; s<m; s*=2); print s}' /proc/meminfo")
		if want := cpus + "\n" + memMiB; got != want {
			t.Fatalf("the guest has %q, want %q", got, want)
		}
	}
	resize := func(req proto.ResizeRequest) *proto.NodeSandbox {
		t.Helper()
		s, err := n.Resize(ctx, "grow", req)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	sh("sleep 4343 >/dev/null 2>&1 & echo $! > /run/pid")
	size("1", "256")
	for range 2 {
		if s := resize(proto.ResizeRequest{VCPUs: 2, MemoryMiB: 512}); s.NextSize != nil || s.Size.VCPUs != 2 || s.Size.MemoryMiB != 512 {
			t.Fatalf("the size is %+v, next %+v", s.Size, s.NextSize)
		}
		size("2", "512")
		if s := resize(proto.ResizeRequest{VCPUs: 1, MemoryMiB: 256}); s.NextSize != nil {
			t.Fatalf("the size is %+v, next %+v", s.Size, s.NextSize)
		}
		size("1", "256")
		hibernate(t, n, "grow")
		if _, err := n.Resume(ctx, "grow"); err != nil {
			t.Fatal(err)
		}
		size("1", "256")
	}
	// Larger for a while: for as long as something works, also once the time is over,
	// and no program ends when it gets smaller again.
	if s := resize(proto.ResizeRequest{VCPUs: 2, MemoryMiB: 512, RevertAfterSec: 60}); s.SizeRevert == nil || s.SizeRevert.MemoryMiB != 256 {
		t.Fatalf("it gets back %+v", s.SizeRevert)
	}
	size("2", "512")
	sh("(while :; do :; done) >/dev/null 2>&1 & echo $! > /run/build")
	look := func(now time.Time) *proto.NodeSandbox {
		t.Helper()
		e, err := n.lock("grow")
		if err != nil {
			t.Fatal(err)
		}
		defer e.op.Unlock()
		e.reverting.look = time.Time{}
		n.tendRevert(ctx, e, now)
		return n.view(e)
	}
	late := time.Now().Add(time.Hour)
	look(late)
	for range 5 { // it is the time that the CPUs work, so this one is real
		time.Sleep(time.Second)
		late = late.Add(time.Second)
		if s := look(late); s.Size.VCPUs != 2 || s.SizeRevert == nil || s.SizeRevert.WaitsFor != proto.RevertWaitsCPU {
			t.Fatalf("with a build that runs: %+v, %+v", s.Size, s.SizeRevert)
		}
	}
	sh("kill $(cat /run/build)")
	var s *proto.NodeSandbox
	for range 9 {
		late = late.Add(revertLook)
		s = look(late)
	}
	if s.SizeRevert != nil || s.NextSize != nil || s.Size.VCPUs != 1 || s.Size.MemoryMiB != 256 {
		t.Fatalf("after the build: %+v, gets back %+v, next %+v", s.Size, s.SizeRevert, s.NextSize)
	}
	size("1", "256")
	// It has the CPUs at once, and the memory only after a restart.
	s = resize(proto.ResizeRequest{VCPUs: 2, MemoryMiB: 1024})
	if s.NextSize == nil || s.NextSize.MemoryMiB != 1024 || s.Size.VCPUs != 2 || s.Size.MemoryMiB != 256 {
		t.Fatalf("the size is %+v, next %+v", s.Size, s.NextSize)
	}
	size("2", "256")
	resize(proto.ResizeRequest{Restart: true})
	if r := awaitRebuild(t, n, "grow"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if got := sh("nproc; test $(awk '/^MemTotal/ {print int($2/1024)}' /proc/meminfo) -gt 700 && echo more"); got != "2\nmore" {
		t.Fatalf("after the restart: %q", got)
	}
}

//go:build linux

package node

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// TestRealFirecrackerNodeIsFull has a node with room for two microVMs. It needs
// what TestRealFirecrackerLifecycle of internal/runtime does.
func TestRealFirecrackerNodeIsFull(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	if _, err := exec.LookPath("jailer"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs root and the jailer in PATH")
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
	n := realNode(t, dir, smallDisks{rt.(*runtime.Firecracker)})
	defer n.Close()
	n.cfg.Resources = DefaultResources
	res := n.resources()
	if res == nil || res.MemoryMiB == 0 || res.CPUs == 0 || res.DiskMiB == 0 || !res.Sane() {
		t.Fatalf("this machine has %+v", res)
	}
	n.cfg.Resources.KeepMemoryMiB, n.cfg.Resources.CPUOvercommit = int(res.MemoryMiB)-256, 0

	create := func(id string) error {
		_, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, MemoryMiB: 128})
		return err
	}
	for _, id := range []string{"a", "b"} {
		if err := create(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := create("c"); !nodeFull(err) {
		t.Fatalf("a third one: %v", err)
	}
	if _, err := n.Fork(t.Context(), "a", "c"); !nodeFull(err) {
		t.Fatalf("a fork: %v", err)
	}
	hibernateReal(t, n, "a")
	if err := create("c"); err != nil {
		t.Fatalf("in the place of one that sleeps: %v", err)
	}
	if _, err := n.Resume(t.Context(), "a"); !errors.Is(err, errNoRoomToWake) {
		t.Fatalf("it woke without room: %v", err)
	}
	if err := n.Destroy(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Resume(t.Context(), "a"); err != nil {
		t.Fatalf("with room again: %v", err)
	}
	e, err := n.acquire(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: "echo awake", Cwd: "/"}); err != nil || r.Stdout != "awake\n" {
		t.Errorf("%+v %v", r, err)
	}
}

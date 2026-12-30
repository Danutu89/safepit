package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Real processes, of a shell that plays runsc: only those of the node go, and
// after a create that failed only those of its sandbox.
func TestGVisorKillStrays(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	program := func(name string) string {
		b, err := os.ReadFile("/bin/sh")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	g := &GVisor{Runsc: filepath.Join(dir, "bin", "link"), DataDir: filepath.Join(dir, "containers")}
	runsc, sentry, other := program("gv/runsc"), program("gv/gvisor-bin/gvisor_sentry"), program("other/runsc")
	if err := os.MkdirAll(filepath.Dir(g.Runsc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(runsc, g.Runsc); err != nil {
		t.Fatal(err)
	}
	run := func(exe, dataDir, id string) chan struct{} {
		t.Helper()
		n := &GVisor{DataDir: dataDir}
		cmd := exec.Command(exe, append([]string{"-c", "echo; read x", "runsc"}, n.newInst(Spec{ID: id}).args("boot", id)...)...)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := out.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		gone := make(chan struct{})
		go func() { _ = cmd.Wait(); close(gone) }()
		t.Cleanup(func() { in.Close(); <-gone })
		return gone
	}
	lives := func(what string, gone chan struct{}) {
		t.Helper()
		select {
		case <-gone:
			t.Errorf("%s was killed", what)
		case <-time.After(50 * time.Millisecond):
		}
	}
	command, sandbox, second := run(runsc, g.DataDir, "sb1"), run(sentry, g.DataDir, "sb1"), run(runsc, g.DataDir, "sb2")
	node2 := run(runsc, g.DataDir+"2", "sb1")
	program2 := run(other, g.DataDir, "sb1")
	// As in an upgrade.
	if err := os.Remove(runsc); err != nil {
		t.Fatal(err)
	}
	program("gv/runsc")

	if ids := g.killStrays("sb1"); !slices.Equal(ids, []string{"sb1"}) {
		t.Errorf("killed those of %v, want sb1", ids)
	}
	waitGone(t, command)
	waitGone(t, sandbox)
	lives("another sandbox", second)
	if ids := g.killStrays(""); !slices.Equal(ids, []string{"sb2"}) {
		t.Errorf("killed those of %v, want sb2", ids)
	}
	waitGone(t, second)
	lives("another node's sandbox", node2)
	lives("another program", program2)
}

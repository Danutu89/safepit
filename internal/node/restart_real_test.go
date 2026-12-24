//go:build linux

package node

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The parts that the tests of a restarted node on a real runtime share. Its
// first life is a process of its own, so that it can be killed.

const firstNodeDir = "SAFEPIT_TEST_FIRST_NODE_DIR"

// shortTempDir is not t.TempDir: a socket's path has at most 107 bytes.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// firstLife leaves a sandbox made from req hibernated and another one running,
// then waits for the node's end.
func firstLife(t *testing.T, n *Node, req proto.NodeCreateRequest) {
	t.Helper()
	req.ID, req.Env = "hibernated", map[string]string{"RESTART_ENV": "from the record"}
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	e, err := n.acquire(t.Context(), "hibernated")
	if err != nil {
		t.Fatal(err)
	}
	// A file on the root filesystem and one process that keeps its memory.
	r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: "echo kept > /root/note; sleep 4242 >/dev/null 2>&1 &", Cwd: "/"})
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		n.reap(t.Context())
		if s, err := n.Get("hibernated"); err == nil && s.State == proto.StateHibernated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sandbox was not hibernated")
		}
	}
	req = proto.NodeCreateRequest{ID: "running", MemoryMiB: req.MemoryMiB}
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("ready\n")
	io.Copy(io.Discard, os.Stdin) // until the test closes it, or kills us
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}

// endFirstNode runs a helper test that calls firstLife on dir and ends it by
// Close or by kill -9.
func endFirstNode(t *testing.T, helper, dir, how string, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+helper+"$")
	cmd.Env = append(append(os.Environ(), firstNodeDir+"="+dir), env...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := bufio.NewReader(stdout)
	if line, err := out.ReadString('\n'); line != "ready\n" {
		rest, _ := io.ReadAll(out)
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the first node: %s%s %v", line, rest, err)
	}
	if how == "Close" {
		stdin.Close()
	} else {
		cmd.Process.Kill()
	}
	if err := cmd.Wait(); how == "Close" && err != nil {
		t.Fatalf("the first node: %v", err)
	}
}

// resumeHibernated checks what the next node has, and that the hibernated
// sandbox resumes with its files, its env and its processes.
func resumeHibernated(t *testing.T, n *Node) *entry {
	t.Helper()
	if _, ok := n.get("running"); ok {
		t.Error("the restarted node has the sandbox that was running")
	}
	if s, err := n.Get("hibernated"); err != nil || s.State != proto.StateHibernated {
		t.Fatalf("the hibernated sandbox after the restart: %+v %v", s, err)
	}
	e, err := n.acquire(t.Context(), "hibernated")
	if err != nil {
		t.Fatal(err)
	}
	guestSays(t, e, `cat /root/note; echo "$RESTART_ENV"`, "kept\nfrom the record\n")
	// Its name is the shell's when busybox runs sleep without an exec; the
	// brackets keep this command out of the count.
	guestSays(t, e, `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline; echo; done | grep -c "[s]leep 4242"`, "1\n")
	return e
}

func guestSays(t *testing.T, e *entry, shell, want string) {
	t.Helper()
	r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: shell, Cwd: "/"})
	if err != nil || r.Stdout != want {
		t.Errorf("%s: %+v %v", shell, r, err)
	}
}

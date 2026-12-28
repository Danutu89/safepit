package runtime

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestExitReason(t *testing.T) {
	const byLimit = "it ran out of memory (576 MiB)"
	for _, c := range []struct{ name, events, want string }{
		{"own limit", "low 0\nhigh 0\nmax 31\noom 1\noom_kill 2\noom_group_kill 0\n", byLimit},
		{"the machine's", "low 0\nhigh 0\nmax 0\noom 0\noom_kill 1\n", exitedNodeMemory},
		{"cgroup v1", "oom_kill_disable 0\nunder_oom 0\noom_kill 1\n", byLimit},
		{"nothing killed", "max 12\noom 0\noom_kill 0\n", exitedByItself},
		{"garbage", "oom_kill\noom_kill many\n\x00", exitedByItself},
	} {
		file := filepath.Join(t.TempDir(), "memory.events")
		if err := os.WriteFile(file, []byte(c.events), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := exitReason(file, Spec{MemoryMiB: 576}); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := exitReason(filepath.Join(t.TempDir(), "none"), Spec{}); got != exitedByItself {
		t.Errorf("no file: %q", got)
	}
}

func waitExited(t *testing.T, rt ExitChecker, id string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if reason, ok := rt.Exited(id); ok {
			return reason
		}
	}
	t.Fatal("still not seen as ended")
	return ""
}

// The end of the output alone proves nothing: the guest can close it itself.
func TestGVisorExited(t *testing.T) {
	const id = "gvexit"
	g := scriptedGVisor(t, `case "$*" in *" create "*) (while [ ! -e "$0.end" ]; do sleep 0.01; done) & ;; esac`)
	g.hostRoot = shortTempDir(t, "sphost-")
	in := g.newInst(Spec{ID: id})
	if err := g.makeSockDir(in); err != nil {
		t.Fatal(err)
	}
	serveFakeAgent(t, in.sockDir)
	if _, err := g.Create(t.Context(), Spec{ID: id, MemoryMiB: 512}); err != nil {
		t.Fatal(err)
	}
	live, err := g.get(id)
	if err != nil {
		t.Fatal(err)
	}
	if reason, ok := g.Exited(id); ok {
		t.Fatalf("a live sandbox ended: %s", reason)
	}
	if err := os.WriteFile(g.Runsc+".end", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-live.output:
	case <-time.After(10 * time.Second):
		t.Fatal("the end of the output was not seen")
	}
	if reason, ok := g.Exited(id); ok {
		t.Fatalf("ended with its agent still answering: %s", reason)
	}

	cg := filepath.Join(g.hostRoot, "sys/fs/cgroup")
	if err := os.MkdirAll(filepath.Join(cg, id), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"cgroup.controllers": "memory", id + "/memory.events": "oom 1\noom_kill 1\n"} {
		if err := os.WriteFile(filepath.Join(cg, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(live.sockDir, gvAgentSock)); err != nil {
		t.Fatal(err)
	}
	want := exitReason(filepath.Join(cg, id, "memory.events"), live.spec)
	if got := waitExited(t, g, id); got != want || got == exitedByItself {
		t.Errorf("reason = %q, want %q", got, want)
	}
	if _, ok := g.Exited("nobody"); ok {
		t.Error("an unknown sandbox ended")
	}
}

func TestLocalExited(t *testing.T) {
	eachLocal(t, func(t *testing.T, l *Local) {
		if _, err := l.Create(t.Context(), Spec{ID: "lx"}); err != nil {
			t.Fatal(err)
		}
		if reason, ok := l.Exited("lx"); ok {
			t.Fatalf("a live sandbox ended: %s", reason)
		}
		if l.AgentBinary == "" {
			return // the agent is this process
		}
		in, err := l.get("lx")
		if err != nil {
			t.Fatal(err)
		}
		if err := in.proc.Process.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if got := waitExited(t, l, "lx"); got != exitedByItself {
			t.Errorf("reason = %q", got)
		}
		if err := l.Destroy(t.Context(), "lx"); err != nil {
			t.Fatal(err)
		}
		if _, ok := l.Exited("lx"); ok {
			t.Error("a destroyed sandbox is said to have ended by itself")
		}
	})
}

// The node's log has what the owner isn't told: how the VMM exited, and the end
// of what it said.
func TestFirecrackerExitDetails(t *testing.T) {
	f := &Firecracker{insts: map[string]*fcInst{}}
	for script, want := range map[string]string{
		"echo Kernel panic; exit 3": "VMM: exit status 3; console: Kernel panic",
		"kill -9 $$":                "VMM: signal: killed; console: ",
		"true":                      "VMM: exit status 0; console: ",
	} {
		proc, err := f.startVMM(t.Context(), "", t.TempDir(), "/bin/sh", []string{"-c", script})
		if err != nil {
			t.Fatal(err)
		}
		f.insts["vm"] = &fcInst{id: "vm", proc: proc}
		waitExited(t, f, "vm")
		if got := f.ExitDetails("vm"); got != want {
			t.Errorf("%s: %q, want %q", script, got, want)
		}
	}
	proc, err := f.startVMM(t.Context(), "", t.TempDir(), "/bin/sh", []string{"-c", "head -c 9000 /dev/zero | tr '\\0' x"})
	if err != nil {
		t.Fatal(err)
	}
	f.insts["vm"] = &fcInst{id: "vm", proc: proc}
	waitExited(t, f, "vm")
	if got := f.ExitDetails("vm"); len(got) > maxExitDetails+100 {
		t.Errorf("%d bytes for the log", len(got))
	}
	if got := f.ExitDetails("none"); got != "" {
		t.Errorf("no sandbox: %q", got)
	}
}

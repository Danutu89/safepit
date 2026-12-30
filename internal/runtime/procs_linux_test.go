package runtime

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// startWithConsole starts a process whose output is a pipe, as a VMM's is.
func startWithConsole(t *testing.T) (cmd *exec.Cmd, out *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("sh", "-c", "echo hello; exec sleep 1000")
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait(); r.Close() })
	return cmd, r
}

// What a node reads of a VMM that another one started: the tests of adoption
// have a fake /proc, this is the real one.
func TestRealProcs(t *testing.T) {
	var procs realProcs
	if id, err := procs.bootID(); err != nil || len(id) != 36 {
		t.Errorf("boot id %q, %v", id, err)
	}
	cmd, out := startWithConsole(t)
	pid := cmd.Process.Pid
	var st unix.Stat_t
	if err := unix.Fstat(int(out.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	info, err := procs.inspect(pid)
	if err != nil {
		t.Fatal(err)
	}
	if info.UID != os.Getuid() || info.StartTime == 0 || info.ExeIno == 0 || info.Console != st.Ino {
		t.Errorf("%+v; want uid %d and the pipe %d", info, os.Getuid(), st.Ino)
	}
	self, err := procs.inspect(os.Getpid())
	if err != nil || self.StartTime > info.StartTime || self.ExeIno == info.ExeIno {
		t.Errorf("this process: %+v, %v; its child: %+v", self, err, info)
	}

	// The console, and only if it is the pipe that the node gave it.
	if f, err := procs.openConsole(pid, st.Ino+1); err == nil {
		f.Close()
		t.Error("another pipe was opened as the console")
	}
	f, err := procs.openConsole(pid, st.Ino)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_ = f.SetReadDeadline(time.Now().Add(10 * time.Second))
	line := make([]byte, 6)
	if _, err := io.ReadFull(f, line); err != nil || string(line) != "hello\n" {
		t.Errorf("the console says %q, %v", line, err)
	}

	attached, err := procs.attach(pid)
	if err != nil {
		t.Fatal(err)
	}
	p := attached.(*pidfdProcess)
	select {
	case <-p.exited():
		t.Fatal("it runs, and counts as ended")
	default:
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.exited():
	case <-time.After(10 * time.Second):
		t.Fatal("its end was not noticed")
	}
	if err := p.Wait(); err != nil {
		t.Error(err)
	}
	cmd.Wait()
	// Its PID may be somebody else's by now: the handle isn't.
	if err := p.Kill(); err != nil {
		t.Errorf("kill of one that ended: %v", err)
	}
	if err := errors.Join(p.Close(), p.Close()); err != nil {
		t.Errorf("closed twice: %v", err)
	}
	if _, err := procs.inspect(pid); err == nil {
		t.Error("a process that ended was inspected")
	}
	if _, err := procs.attach(pid); err == nil {
		t.Error("attached to a process that ended")
	}
	if _, err := procs.openConsole(pid, st.Ino); err == nil {
		t.Error("the console of a process that ended")
	}
}

func TestRealPeer(t *testing.T) {
	sock := filepath.Join(shortTempDir(t, "peer"), "s")
	if _, err := (realProcs{}).peer(sock); err == nil {
		t.Error("nobody listens, and somebody was found")
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if pid, err := (realProcs{}).peer(sock); err != nil || pid != os.Getpid() {
		t.Errorf("listener %d, %v; want %d", pid, err, os.Getpid())
	}
}

// Between two filesystems nothing can be cloned: the copy is whole and keeps
// the holes.
func TestCopyBetweenFilesystems(t *testing.T) {
	const shm = "/dev/shm"
	dir := t.TempDir()
	var a, b unix.Stat_t
	if unix.Stat(shm, &a) != nil || unix.Access(shm, unix.W_OK) != nil {
		t.Skip("no /dev/shm")
	}
	if err := unix.Stat(dir, &b); err != nil || a.Dev == b.Dev {
		t.Skip("only one filesystem")
	}
	src, err := os.CreateTemp(shm, "safepit-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(src.Name())
	defer src.Close()
	if _, err := src.WriteAt([]byte("the end"), 32<<20); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "copy")
	if err := os.WriteFile(dst, []byte("from before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cloneOrCopy(src.Name(), dst); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || len(got) != 32<<20+7 || string(got[32<<20:]) != "the end" || got[0] != 0 {
		t.Errorf("a copy of %d bytes, %v", len(got), err)
	}
	if err := unix.Stat(dst, &b); err != nil || b.Blocks*512 > 1<<20 {
		t.Errorf("the hole takes %d bytes of disk, %v", b.Blocks*512, err)
	}
	if err := cloneOrCopy(filepath.Join(dir, "gone"), dst); err == nil {
		t.Error("a copy of nothing")
	}
}

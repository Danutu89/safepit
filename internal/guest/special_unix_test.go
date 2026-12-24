//go:build unix

package guest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// `server &` in a background shell outlives the shell, the leader of the
// group. Killing the process must still take the whole group down.
func TestKillReachesTheGroupAfterItsLeaderExited(t *testing.T) {
	s, c := newTestGuest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pidFile := filepath.Join(s.cfg.Root, "child")
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "sleep 60 & echo $! > " + pidFile + ".tmp; mv " + pidFile + ".tmp " + pidFile, Background: true})
	if err != nil || res.PID == 0 {
		t.Fatalf("start: %+v %v", res, err)
	}
	t.Cleanup(func() { syscall.Kill(-res.PID, syscall.SIGKILL) })
	alive := func() bool { return groupAlive(res.PID) }
	waitFor(t, "the leader to exit", func() bool {
		st, err := c.Status(ctx)
		return err == nil && st.Background == 0
	})
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatal(err)
	}
	if !alive() {
		t.Fatal("the child died with its leader; the test proves nothing")
	}
	if err := c.Kill(ctx, res.PID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the group to die", func() bool { return !alive() })

	// The number may belong to someone else from now on.
	s.mu.Lock()
	p := s.procs[res.PID]
	s.mu.Unlock()
	if p.kill(); !p.gone {
		t.Error("the empty group is still considered ours")
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// Opening a FIFO blocks until someone writes to it, and a write through the
// API would replace a device with a plain file.
func TestFilesRefusesWhatIsNotARegularFile(t *testing.T) {
	s, c := newTestGuest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	fifo := filepath.Join(s.cfg.Root, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// A read that blocks fails the test; without this it would also hang it.
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
	})
	if err := os.Symlink("/dev/null", filepath.Join(s.cfg.Root, "null")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.cfg.Root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/fifo": "not a regular file", "/null": "not a regular file", "/dir": "is a directory"} {
		if _, err := c.ReadFile(ctx, path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("read %s: %v, want %q", path, err, want)
		}
		if err := c.WriteFile(ctx, path, []byte("x")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("write %s: %v, want %q", path, err, want)
		}
	}
	if st, err := os.Lstat(fifo); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("the FIFO was replaced: %v %v", st, err)
	}
}

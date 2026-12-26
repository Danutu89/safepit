//go:build unix

package guest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func TestKeepAwake(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc/safepit/keep-awake.d")
	pidfile := filepath.Join(root, "runner.pid")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "navi"), pidfile+"\n")
	s, err := New(Config{Root: root, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := func(when string, n int) {
		t.Helper()
		if got := s.Status().Background; got != n {
			t.Errorf("%s: background %d, want %d", when, got, n)
		}
	}
	want("no pid file", 0)

	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	write(pidfile, strconv.Itoa(cmd.Process.Pid)+"\n")
	want("the service runs", 1)
	write(filepath.Join(dir, "later"), pidfile+"\n")
	want("a file added after boot", 1)
	cmd.Process.Kill()
	cmd.Wait()
	want("the service ended", 0)

	for _, junk := range []string{"", "x", "0", "-1", "1"} {
		write(pidfile, junk)
		want("pid file "+strconv.Quote(junk), 0)
	}
	os.Remove(pidfile)
	if err := syscall.Mkfifo(pidfile, 0o644); err != nil {
		t.Fatal(err)
	}
	want("a pipe as the pid file", 0)
}

//go:build linux

package servicelink

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A node that is root is nobody for a service, and root again afterwards.
func TestDialHostIsNobody(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir, err := os.MkdirTemp("/tmp", "sp-link-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DialHost(t.Context(), path); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a socket of root: %v", err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		c, err := DialHost(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		rc, err := s.(*net.UnixConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var cred *unix.Ucred
		if cerr := rc.Control(func(fd uintptr) { cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); cerr != nil || err != nil {
			t.Fatal(cerr, err)
		}
		if cred.Uid != nobody || cred.Gid != nobody {
			t.Errorf("the service sees user %d, group %d", cred.Uid, cred.Gid)
		}
		c.Close()
		s.Close()
	}
	// Every thread of the process is root.
	tasks, err := filepath.Glob("/proc/self/task/*")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if b, err := os.ReadFile(task + "/status"); err == nil && !rootStatus(string(b)) {
			t.Errorf("%s: %s", task, b)
		}
	}
}

func rootStatus(status string) bool {
	return strings.Contains(status, "\nUid:\t0\t0\t0\t0\n") && strings.Contains(status, "\nGid:\t0\t0\t0\t0\n")
}

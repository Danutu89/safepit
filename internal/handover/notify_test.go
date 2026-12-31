package handover

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What systemd does with the two messages of a process that has handed over.
func TestNotify(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := NotifyBarrier(time.Second); err != nil || Notify("READY=1") != nil {
		t.Errorf("without systemd: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", "spn-") // short: a socket is in there
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "notify")
	systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	t.Setenv("NOTIFY_SOCKET", path)

	read := func() (string, []int) {
		t.Helper()
		b, oob := make([]byte, 100), make([]byte, 100)
		if err := systemd.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		n, on, _, _, err := systemd.ReadMsgUnix(b, oob)
		if err != nil {
			t.Fatal(err)
		}
		var fds []int
		if on > 0 {
			msgs, err := syscall.ParseSocketControlMessage(oob[:on])
			if err != nil || len(msgs) != 1 {
				t.Fatalf("%d control messages: %v", len(msgs), err)
			}
			if fds, err = syscall.ParseUnixRights(&msgs[0]); err != nil {
				t.Fatal(err)
			}
		}
		return string(b[:n]), fds
	}
	if err := Notify("MAINPID=1", "STATUS=x"); err != nil {
		t.Fatal(err)
	}
	if m, _ := read(); m != "MAINPID=1\nSTATUS=x" {
		t.Errorf("said %q", m)
	}

	done := make(chan error, 1)
	go func() { done <- NotifyBarrier(5 * time.Second) }()
	m, fds := read()
	if m != "BARRIER=1" || len(fds) != 1 {
		t.Fatalf("said %q with %d files", m, len(fds))
	}
	select {
	case err := <-done:
		t.Fatalf("it did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	syscall.Close(fds[0])
	if err := <-done; err != nil {
		t.Error(err)
	}

	go func() { done <- NotifyBarrier(20 * time.Millisecond) }()
	_, fds = read()
	defer syscall.Close(fds[0])
	if err := <-done; err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Errorf("nobody closed the pipe: %v", err)
	}
}

// Package x11test runs real X servers for tests.
package x11test

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Start runs a real X server with a screen of 640x480 and returns its
// number: Xvnc, the one of the templates, or Xvfb.
func Start(t *testing.T, program string) int {
	t.Helper()
	return start(t, program, filepath.Join(t.TempDir(), "vnc.sock"))
}

// StartVNC runs Xvnc and returns also the Unix socket where VNC clients
// connect, without a password.
func StartVNC(t *testing.T) (display int, socket string) {
	t.Helper()
	socket = filepath.Join(t.TempDir(), "vnc.sock")
	return start(t, "Xvnc", socket), socket
}

func start(t *testing.T, program, vncSocket string) int {
	t.Helper()
	path, err := exec.LookPath(program)
	if err != nil {
		t.Skipf("%s is not installed", program)
	}
	// Without -noreset it starts anew each time its last client leaves.
	args := []string{"-displayfd", "3", "-nolisten", "tcp", "-noreset"}
	if program == "Xvnc" {
		args = append(args, "-geometry", "640x480", "-depth", "24", "-SecurityTypes", "None", "-rfbport", "-1",
			"-rfbunixpath", vncSocket)
	} else {
		args = append(args, "-screen", "0", "640x480x24")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd := exec.Command(path, args...)
	cmd.ExtraFiles = []*os.File{w}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { stop(t, cmd) })
	_ = r.SetReadDeadline(time.Now().Add(20 * time.Second))
	// The number and the line break come apart, and a server that can't write
	// the second one gives up.
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatalf("%s did not start: %v", program, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// stop ends an X server and fails the test when that takes a kill. SIGINT only
// sets a flag in the server. One that comes between its last look at the flag
// and its wait for events is seen at the next event, which may never come (the
// comment "minimize race" in its os/WaitFor.c): so it is sent again.
func stop(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(ended)
	}()
	for range 10 {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-ended:
			return
		case <-time.After(time.Second):
		}
	}
	_ = cmd.Process.Kill()
	<-ended
	t.Errorf("%s did not end 10 s after SIGINT", filepath.Base(cmd.Path))
}

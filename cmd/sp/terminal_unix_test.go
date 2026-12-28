//go:build linux || darwin

package main

import (
	"io"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func startTerminal(t *testing.T, args ...string) *ttyLogin {
	t.Helper()
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	for i := range args {
		args[i] = strings.ReplaceAll(args[i], "ID", id)
	}
	return startOnTTY(t, map[string]string{"TERM": "xterm-256color"}, args...)
}

func (l *ttyLogin) resize(t *testing.T, rows, cols uint16) {
	t.Helper()
	if err := unix.IoctlSetWinsize(int(l.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols}); err != nil {
		t.Fatal(err)
	}
}

func TestExecTTY(t *testing.T) {
	l := startTerminal(t, "exec", "-it", "ID", "--", "sh", "-c",
		`echo "term $TERM"; echo ready; until test "$(stty size)" = "41 132"; do sleep 0.05; done; echo resized; read x; echo "got $x"; exit 9`)
	l.waitFor(t, "ready")
	l.waitFor(t, "term xterm-256color")
	if l.echo(t) {
		t.Error("the local terminal still echoes: every key would show twice")
	}
	l.resize(t, 41, 132)
	l.waitFor(t, "resized")
	io.WriteString(l.master, "hello\r")
	st := l.wait(t)
	l.waitFor(t, "got hello")
	if st.ExitCode() != 9 {
		t.Errorf("exit %d, want 9; output %q", st.ExitCode(), l.output())
	}
	if !l.echo(t) {
		t.Error("the terminal was left raw")
	}
}

// Ctrl-C belongs to the program in the sandbox, not to sp.
func TestShellTTY(t *testing.T) {
	l := startTerminal(t, "shell", "-e", "GREETING=salut", "ID")
	io.WriteString(l.master, "echo $GREETING-$((40+2))\r")
	l.waitFor(t, "salut-42")
	// Printed by the job itself, which by then is the one Ctrl-C goes to.
	io.WriteString(l.master, "sh -c 'echo sleeping-$((1+0)); exec sleep 60'\r")
	l.waitFor(t, "sleeping-1")
	io.WriteString(l.master, "\x03")
	io.WriteString(l.master, "echo alive-$((2+3))\r")
	l.waitFor(t, "alive-5") // long before the sleep would end by itself
	io.WriteString(l.master, "exit 3\r")
	if st := l.wait(t); st.ExitCode() != 3 {
		t.Errorf("exit %d, want 3; output %q", st.ExitCode(), l.output())
	}
	if !l.echo(t) {
		t.Error("the terminal was left raw")
	}
}

func TestTTYRestoredOnSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			l := startTerminal(t, "exec", "-t", "ID", "--", "sh", "-c", "echo ready; exec cat")
			l.waitFor(t, "ready")
			l.cmd.Process.Signal(sig)
			st := l.wait(t)
			if !l.echo(t) {
				t.Error("the terminal was left raw")
			}
			if st.ExitCode() != 130 {
				t.Errorf("exit %d", st.ExitCode())
			}
		})
	}
}

func TestExecTTYRefusals(t *testing.T) {
	for want, args := range map[string][]string{
		"needs a terminal": {"-it", "abc", "--", "sh"},
		"--timeout":        {"-t", "--timeout", "5s", "abc", "--", "sh"},
	} {
		if code, _, _, err := runExecCLI(t, "", args); code != 125 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: exit %d, %v", args, code, err)
		}
	}
}

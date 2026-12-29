//go:build linux || darwin

package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestTTYHelper is not a test: startOnTTY runs the test binary again with it, as
// a real `sp` process that owns a terminal.
func TestTTYHelper(t *testing.T) {
	args := os.Getenv("SAFEPIT_TEST_TTY_ARGS")
	if args == "" {
		t.Skip("helper process of the TTY tests")
	}
	os.Args = append([]string{"safepit"}, strings.Split(args, "\n")...)
	main()
	os.Exit(0)
}

type ttyLogin struct {
	cmd    *exec.Cmd
	master *os.File
	slave  *os.File // kept open so the terminal outlives the process

	mu  sync.Mutex
	out bytes.Buffer
}

func startLoginOnTTY(t *testing.T, url string) *ttyLogin {
	t.Helper()
	home := t.TempDir()
	return startOnTTY(t, map[string]string{"HOME": home, "XDG_CONFIG_HOME": home, "SAFEPIT_URL": "", "SAFEPIT_API_KEY": ""}, "login", "--url", url)
}

func startOnTTY(t *testing.T, env map[string]string, args ...string) *ttyLogin {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
	t.Setenv("SAFEPIT_TEST_TTY_ARGS", strings.Join(args, "\n"))
	master, slave, err := openPTY()
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	l := &ttyLogin{master: master, slave: slave}
	l.cmd = exec.Command(os.Args[0], "-test.run=^TestTTYHelper$")
	l.cmd.Stdin, l.cmd.Stdout, l.cmd.Stderr = slave, slave, slave
	l.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := l.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			l.mu.Lock()
			l.out.Write(buf[:n])
			l.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		l.cmd.Process.Kill()
		l.cmd.Wait()
		slave.Close()
		<-copied
		master.Close()
	})
	return l
}

func (l *ttyLogin) output() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.String()
}

func (l *ttyLogin) waitFor(t *testing.T, text string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(l.output(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in output %q", text, l.output())
		}
		time.Sleep(time.Millisecond)
	}
}

func (l *ttyLogin) echo(t *testing.T) bool {
	t.Helper()
	// Through the master: macOS revokes the slave when the process exits.
	tio, err := unix.IoctlGetTermios(int(l.master.Fd()), cliTermiosGet)
	if err != nil {
		t.Fatal(err)
	}
	return tio.Lflag&unix.ECHO != 0
}

func (l *ttyLogin) wait(t *testing.T) *os.ProcessState {
	t.Helper()
	timer := time.AfterFunc(10*time.Second, func() { l.cmd.Process.Kill() })
	defer timer.Stop()
	l.cmd.Wait()
	return l.cmd.ProcessState
}

func TestLoginPromptOnTTY(t *testing.T) {
	const key = "sp_tty_typed_key"
	var keyArrived atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyArrived.Store(r.Header.Get("Authorization") == "Bearer "+key)
		io.WriteString(w, "[]")
	}))
	defer srv.Close()

	l := startLoginOnTTY(t, srv.URL)
	l.waitFor(t, "API key: ")
	if l.echo(t) {
		t.Error("echo is on while the key is typed")
	}
	io.WriteString(l.master, key+"\n")
	st := l.wait(t)
	l.waitFor(t, "logged in to")
	if st.ExitCode() != 0 || !keyArrived.Load() {
		t.Errorf("exit=%d, key arrived=%v, output=%q", st.ExitCode(), keyArrived.Load(), l.output())
	}
	if strings.Contains(l.output(), key) {
		t.Error("the typed key was printed on the terminal")
	}
	if !l.echo(t) {
		t.Error("echo was left off")
	}
}

// Whatever ends the prompt, the user's shell gets a terminal that echoes. The
// signal is sent the moment the prompt shows up, several times, because the
// window between turning echo off and catching signals is small.
func TestLoginPromptInterruptedRestoresEcho(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/safepit" && r.Header.Get("Authorization") == "" {
			http.NotFound(w, r) // it asks for a key then
			return
		}
		requests.Add(1)
	}))
	defer srv.Close()
	send := func(sig syscall.Signal) func(*ttyLogin) {
		return func(l *ttyLogin) { l.cmd.Process.Signal(sig) }
	}
	for name, interrupt := range map[string]func(*ttyLogin){
		"ctrl-c": func(l *ttyLogin) { io.WriteString(l.master, "\x03") },
		"ctrl-c after some input": func(l *ttyLogin) {
			io.WriteString(l.master, "sp_partial")
			io.WriteString(l.master, "\x03")
		},
		"ctrl-backslash": func(l *ttyLogin) { io.WriteString(l.master, "\x1c") },
		"SIGTERM":        send(syscall.SIGTERM),
		"SIGHUP":         send(syscall.SIGHUP),
	} {
		t.Run(name, func(t *testing.T) {
			for range 5 {
				l := startLoginOnTTY(t, srv.URL)
				l.waitFor(t, "API key: ")
				interrupt(l)
				st := l.wait(t)
				if !l.echo(t) {
					t.Fatalf("echo was left off (%v)", st)
				}
				l.waitFor(t, "interrupted")
				if st.ExitCode() != 1 {
					t.Fatalf("%v, output %q", st, l.output())
				}
				if strings.Contains(l.output(), "sp_partial") {
					t.Fatal("typed input was echoed")
				}
			}
		})
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("an interrupted login sent %d requests", n)
	}
}

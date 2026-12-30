//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A serverProcess is `sp server` as a process of its own.
type serverProcess struct {
	cmd  *exec.Cmd
	log  lockedLog
	done chan struct{}
}

func startStoppable(t *testing.T, args ...string) *serverProcess {
	t.Helper()
	dir, err := os.MkdirTemp("", "s") // short, for the sockets of the sandboxes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p := &serverProcess{done: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], "-test.run=^TestSafepitHelper$")
	args = append([]string{"server", "--listen=127.0.0.1:0", "--runtime=local", "--data-dir=" + filepath.Join(dir, "data")}, args...)
	p.cmd.Env = append(os.Environ(), "TMPDIR="+dir, "SAFEPIT_TEST_ARGS="+strings.Join(args, "\n"))
	p.cmd.Stdout, p.cmd.Stderr = &p.log, &p.log
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.done
	})
	return p
}

func (p *serverProcess) ended(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(within):
		t.Fatalf("still there after %v", within)
	}
}

func (p *serverProcess) logs(t *testing.T, what string) {
	t.Helper()
	eventually(t, "the log to have "+what, func() bool { return strings.Contains(p.log.String(), what) })
}

var (
	printedKey = regexp.MustCompile(`API key: +(sp_[0-9a-f]+)`)
	printedURL = regexp.MustCompile(`gateway on (http://\S+)`)
)

type commandEnd struct {
	out  string
	code int
	err  error
}

// hold runs a command in a new sandbox of p that ends once release is called.
func (p *serverProcess) hold(t *testing.T) (end <-chan commandEnd, release func()) {
	t.Helper()
	eventually(t, "the key", func() bool { return printedKey.MatchString(p.log.String()) })
	base, key := printedURL.FindStringSubmatch(p.log.String())[1], printedKey.FindStringSubmatch(p.log.String())[1]
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	sb, err := createSandbox(t.Context(), hc, base, key, proto.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	begun, let := filepath.Join(dir, "begun"), filepath.Join(dir, "let")
	g := &guest.Client{Base: base + "/v1/sandboxes/" + sb.ID, Public: true, HTTP: hc, Header: http.Header{"Authorization": {"Bearer " + key}}}
	out := make(chan commandEnd, 1)
	go func() {
		res, err := g.Exec(context.Background(), proto.ExecRequest{Shell: fmt.Sprintf("touch %s; until [ -e %s ]; do sleep 0.02; done; echo end; exit 7", begun, let)})
		out <- commandEnd{res.Stdout, res.ExitCode, err}
	}()
	eventually(t, "the command to begin", func() bool { _, err := os.Stat(begun); return err == nil })
	return out, func() {
		if err := os.WriteFile(let, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
}

func TestSignalLetsACommandFinish(t *testing.T) {
	p := startStoppable(t)
	end, release := p.hold(t)
	p.cmd.Process.Signal(syscall.SIGTERM)
	p.logs(t, "letting what runs finish for up to 30s (requests: 1)")
	release()
	if e := <-end; e.err != nil || e.code != 7 || e.out != "end\n" {
		t.Errorf("%+v", e)
	}
	p.ended(t, 15*time.Second)
	if code := p.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

// Who presses Ctrl-C twice doesn't wait for the command.
func TestSecondSignalCutsTheCommand(t *testing.T) {
	p := startStoppable(t, "--shutdown-timeout=10m")
	end, _ := p.hold(t)
	p.cmd.Process.Signal(syscall.SIGINT)
	p.logs(t, "again cuts it")
	p.cmd.Process.Signal(syscall.SIGINT)
	p.ended(t, 20*time.Second)
	if code := p.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if e := <-end; e.err == nil {
		t.Errorf("cut, but its client got %+v", e)
	}
}

// systemd calls a unit failed whose process ends with another code than 0.
func TestStopThatCutsIsNoFailure(t *testing.T) {
	p := startStoppable(t, "--shutdown-timeout=200ms")
	end, _ := p.hold(t)
	p.cmd.Process.Signal(syscall.SIGTERM)
	p.ended(t, 20*time.Second)
	if code := p.cmd.ProcessState.ExitCode(); code != 0 || !strings.Contains(p.log.String(), "cut what had not finished after 200ms") {
		t.Errorf("exit code %d", code)
	}
	if e := <-end; e.err == nil {
		t.Errorf("cut, but its client got %+v", e)
	}
}

// A start that hangs, here on a database that never answers, ends with a few
// Ctrl-C and needs no kill -9.
func TestSignalsEndAStartThatHangs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	asked := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			asked <- c
		}
	}()
	p := startStoppable(t, "--store=postgres://u@"+ln.Addr().String()+"/db?sslmode=disable")
	select {
	case c := <-asked:
		defer c.Close()
	case <-p.done:
		t.Fatalf("ended by itself: %s", p.log.String())
	case <-time.After(30 * time.Second):
		t.Fatal("it never asked the database")
	}
	for range 3 {
		p.cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-p.done:
			return
		case <-time.After(300 * time.Millisecond): // two at once may count as one
		}
	}
	p.ended(t, 5*time.Second)
}

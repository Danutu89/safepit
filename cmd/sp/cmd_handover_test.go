//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
)

// realServer is sp server in processes of its own, which take each other's
// place.
type realServer struct {
	t         *testing.T
	dir, addr string
	key       string
}

func (s *realServer) flags(more ...string) []string {
	return append([]string{"--data-dir", s.dir, "--listen", s.addr, "--runtime", "local", "--id", "n1", "--shutdown-timeout", "1s", "--tls", "off"}, more...)
}

func (s *realServer) log() string {
	b, _ := os.ReadFile(filepath.Join(s.dir, "log"))
	return string(b)
}

// sp runs a command, whose output comes back. What it leaves running logs.
func (s *realServer) sp(args ...string) (string, error) {
	s.t.Helper()
	log, err := os.OpenFile(filepath.Join(s.dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		s.t.Fatal(err)
	}
	defer log.Close()
	c, _ := helperCommand(args)
	var out bytes.Buffer
	pr, pw, err := os.Pipe()
	if err != nil {
		s.t.Fatal(err)
	}
	defer pr.Close()
	c.Stdout, c.Stderr = pw, log
	read := make(chan struct{})
	if err := c.Start(); err != nil {
		s.t.Fatal(err)
	}
	pw.Close()
	go func() { io.Copy(&out, pr); close(read) }()
	err = c.Wait()
	select {
	case <-read:
	case <-time.After(200 * time.Millisecond): // the new server has it too
		pr.Close()
		<-read
	}
	return out.String(), err
}

func startRealServer(t *testing.T) *realServer {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "spproc-") // short: sockets are in there
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &realServer{t: t, dir: dir, addr: ln.Addr().String()}
	ln.Close()
	c, _ := helperCommand(append([]string{"server"}, s.flags()...))
	log, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	c.Stdout, c.Stderr = log, log
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { c.Wait(); close(gone) }()
	t.Cleanup(func() {
		c.Process.Kill()
		<-gone
		for _, pid := range pidsOf(s.log()) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
		if t.Failed() {
			t.Logf("log:\n%s", s.log())
		}
		os.RemoveAll(dir)
	})
	key := regexp.MustCompile(`API key: +(sp_\S+)`)
	eventually(t, "the server runs", func() bool {
		m := key.FindStringSubmatch(s.log())
		if m != nil {
			s.key = m[1]
		}
		return m != nil
	})
	return s
}

// pidsOf are the processes that took over, as the log says.
func pidsOf(log string) (pids []int) {
	for _, m := range regexp.MustCompile(`handed over to a new process.* pid=(\d+)`).FindAllStringSubmatch(log, -1) {
		var pid int
		fmt.Sscan(m[1], &pid)
		pids = append(pids, pid)
	}
	return pids
}

func (s *realServer) status() (st app.Status) {
	s.t.Helper()
	out, err := s.sp("server", "status", "--data-dir", s.dir, "--json")
	if err != nil {
		s.t.Fatalf("%v: %s", err, out)
	}
	if err := json.NewDecoder(strings.NewReader(out)).Decode(&st); err != nil {
		s.t.Fatalf("%v: %q", err, out)
	}
	return st
}

func (s *realServer) call(hc *http.Client, method, path string, in, out any) error {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(method, "http://"+s.addr+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+s.key)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode >= 300 {
		err = fmt.Errorf("%s: %s", resp.Status, body)
	}
	if err == nil && out != nil {
		err = json.Unmarshal(body, out)
	}
	return err
}

func TestServerHandoverBetweenProcesses(t *testing.T) {
	s := startRealServer(t)
	first := s.status()
	if first.PID == 0 || first.Restart != "" {
		t.Fatalf("status: %+v", first)
	}
	var stop atomic.Bool
	calls := make(chan string, 1)
	go func() {
		hc := &http.Client{Timeout: 10 * time.Second}
		defer hc.CloseIdleConnections()
		for n := 0; ; n++ {
			if stop.Load() {
				calls <- fmt.Sprintf("ok %d", n)
				return
			}
			if err := s.call(hc, "GET", "/v1/sandboxes", nil, nil); err != nil {
				calls <- err.Error()
				return
			}
		}
	}()
	out, err := s.sp(append([]string{"server", "handover", "--settle-timeout=5s"}, s.flags()...)...)
	if err != nil || !strings.Contains(out, "took over from") {
		t.Fatalf("%v: %s", err, out)
	}
	second := s.status()
	if second.PID == first.PID {
		t.Fatal("the same process still has the server")
	}
	eventually(t, "the old process ends", func() bool { return syscall.Kill(first.PID, 0) != nil || len(s.status().Old) == 0 })

	// What it can't do leaves the server as it is.
	for name, args := range map[string][]string{
		"another node": s.flags("--id", "n2"), "another role": s.flags("--role", "gateway"), "a wrong flag": s.flags("--tls", "nonsense"),
	} {
		if out, err := s.sp(append([]string{"server", "handover"}, args...)...); err == nil {
			t.Errorf("%s: handed over: %s", name, out)
		}
	}
	if now := s.status(); now.PID != second.PID {
		t.Errorf("pid %d has the server, not %d", now.PID, second.PID)
	}
	stop.Store(true)
	if r := <-calls; !strings.HasPrefix(r, "ok ") {
		t.Errorf("a client during all that: %s", r)
	}
	// It is a server like any other.
	syscall.Kill(second.PID, syscall.SIGTERM)
	eventually(t, "it stops", func() bool { return syscall.Kill(second.PID, 0) != nil })
	if out, err := s.sp("server", "status", "--data-dir", s.dir); err == nil {
		t.Errorf("a server that stopped has a status: %s", out)
	}
}

// A sandbox that ends with its process holds a handover up, unless that is fine.
func TestServerHandoverLosesASandboxOnlyWhenAllowed(t *testing.T) {
	s := startRealServer(t)
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	var sb proto.Sandbox
	if err := s.call(hc, "POST", "/v1/sandboxes", map[string]any{}, &sb); err != nil {
		t.Fatal(err)
	}
	if b := s.status().Blockers; len(b) != 1 || b[0].Sandbox != sb.ID {
		t.Errorf("blockers: %v", b)
	}
	if out, err := s.sp(append([]string{"server", "handover"}, s.flags()...)...); err == nil {
		t.Fatalf("handed over: %s", out)
	}
	if !strings.Contains(s.log(), "--allow-loss") {
		t.Errorf("nobody says what to do:\n%s", s.log())
	}
	if err := s.call(hc, "GET", "/v1/sandboxes/"+sb.ID, nil, &sb); err != nil || sb.State != proto.StateRunning {
		t.Fatalf("the sandbox is %s: %v", sb.State, err)
	}
	if out, err := s.sp(append([]string{"server", "handover", "--allow-loss"}, s.flags()...)...); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	eventually(t, "the sandbox is not shown as running", func() bool {
		var all []proto.Sandbox
		if err := s.call(hc, "GET", "/v1/sandboxes", nil, &all); err != nil {
			t.Fatal(err)
		}
		return !slices.ContainsFunc(all, func(b proto.Sandbox) bool { return b.ID == sb.ID && b.State == proto.StateRunning })
	})
	if err := s.call(hc, "POST", "/v1/sandboxes", map[string]any{}, &sb); err != nil {
		t.Errorf("a create afterwards: %v", err)
	}
}

// sp server upgrade names the binary to start and the flags in next-version,
// since a reload takes no arguments.
func TestHandoverStartsTheNextVersion(t *testing.T) {
	s := startRealServer(t)
	first := s.status()
	next := filepath.Join(s.dir, "next-sp")
	script := `#!/bin/sh
[ "$1 $2" != "release handover" ] || { echo ` + fmt.Sprint(handover.Protocol) + `; exit; }
echo "$@" >> '` + s.dir + `/next-started'
SAFEPIT_TEST_ARGS=$(printf '%s\n' "$@") exec '` + testBinary + `' '-test.run=^TestSafepitHelper$'
`
	if err := os.WriteFile(next, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeNextVersion(s.dir, next, app.TakeOptions{AllowLoss: true}); err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	if err := s.call(hc, "POST", "/v1/sandboxes", map[string]any{}, nil); err != nil { // of the local runtime: it ends
		t.Fatal(err)
	}
	if out, err := s.sp(append([]string{"server", "handover"}, s.flags()...)...); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if s.status().PID == first.PID {
		t.Error("the same process still has the server")
	}
	if b, _ := os.ReadFile(filepath.Join(s.dir, "next-started")); !strings.HasPrefix(string(b), "server --data-dir "+s.dir) {
		t.Errorf("the next version was started with %q", b)
	}

	// A version from before handovers would be a second server on the same data.
	second := s.status()
	if err := os.WriteFile(next, []byte("#!/bin/sh\n[ \"$1\" != release ] || exit 2\ntouch '"+s.dir+"/old-started'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := s.sp(append([]string{"server", "handover"}, s.flags()...)...); err == nil {
		t.Errorf("handed over to a version that can't: %s", out)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "old-started")); err == nil {
		t.Error("it was started")
	}
	if now := s.status(); now.PID != second.PID {
		t.Errorf("pid %d has the server, not %d", now.PID, second.PID)
	}
}

func TestReadNextVersion(t *testing.T) {
	dir := t.TempDir()
	if p, _, err := readNextVersion(dir, app.TakeOptions{}); p != "" || err != nil {
		t.Errorf("without the file: %q, %v", p, err)
	}
	sp, open := filepath.Join(dir, "sp"), filepath.Join(dir, "open")
	for p, mode := range map[string]os.FileMode{sp: 0o755, open: 0o777} {
		if err := errors.Join(os.WriteFile(p, nil, 0o600), os.Chmod(p, mode)); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, nextVersionFile)
	if err := writeNextVersion(dir, sp, app.TakeOptions{EndOld: true}); err != nil {
		t.Fatal(err)
	}
	if p, opt, err := readNextVersion(dir, app.TakeOptions{AllowLoss: true}); p != sp || !opt.EndOld || !opt.AllowLoss || err != nil {
		t.Errorf("%q %+v %v", p, opt, err)
	}
	if err := os.Chmod(file, 0o622); err != nil {
		t.Fatal(err)
	}
	if p, _, err := readNextVersion(dir, app.TakeOptions{}); err == nil {
		t.Errorf("others can write the file: %q", p)
	}
	for _, bad := range []string{"", "sp\n", open + "\n", dir + "\n", dir + "/none\n", sp + "\n--data-dir=/x\n"} {
		os.Remove(file)
		if err := os.WriteFile(file, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if p, _, err := readNextVersion(dir, app.TakeOptions{}); err == nil {
			t.Errorf("%q: %q", bad, p)
		}
	}
	os.Remove(file)
	if err := os.Symlink(sp, file); err != nil {
		t.Fatal(err)
	}
	if p, _, err := readNextVersion(dir, app.TakeOptions{}); err == nil {
		t.Errorf("a link: %q", p)
	}
	for _, args := range [][]string{{"--data-dir=/d", "--x"}, {"-data-dir", "/d"}, {"--id", "a", "--data-dir", "/c", "--data-dir=/d"}} {
		if d := dataDirOf(args); d != "/d" {
			t.Errorf("%v: %s", args, d)
		}
	}
}

func TestHandoverFlags(t *testing.T) {
	opt, rest, help, err := handoverFlags([]string{"--data-dir=x", "--allow-loss", "--settle-timeout", "5s", "--id", "end-old", "--end-old=false"})
	if err != nil || help || !opt.AllowLoss || opt.EndOld || opt.SettleTimeout != 5*time.Second ||
		!slices.Equal(rest, []string{"--data-dir=x", "--id", "end-old"}) {
		t.Errorf("%+v %v %v %v", opt, rest, help, err)
	}
	for _, bad := range [][]string{{"--settle-timeout"}, {"--settle-timeout", "x"}, {"--settle-timeout=0s"}, {"--allow-loss=maybe"}} {
		if _, _, _, err := handoverFlags(bad); err == nil {
			t.Errorf("%v is fine", bad)
		}
	}
}

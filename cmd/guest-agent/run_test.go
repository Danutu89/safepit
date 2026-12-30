package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/transport"
	"github.com/Danutu89/safepit/internal/version"
)

// With this in its environment the test binary is the agent.
const asAgent = "SAFEPIT_TEST_GUEST_AGENT"

func TestMain(m *testing.M) {
	if os.Getenv(asAgent) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// agentCmd is the agent as a process of its own.
func agentCmd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(os.Environ(), asAgent+"=1", "GORACE=atexit_sleep_ms=0")
	return cmd
}

// startAgent runs main in this process, until the returned stop, which ends it
// as the system would, with a signal.
func startAgent(t *testing.T, args ...string) (stop func()) {
	t.Helper()
	oldArgs, oldFlags := os.Args, flag.CommandLine
	os.Args = append([]string{"guest-agent"}, args...)
	flag.CommandLine = flag.NewFlagSet("guest-agent", flag.PanicOnError)
	// A signal before main listens for it must not end the tests.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGTERM)
	done := make(chan struct{})
	go func() { defer close(done); main() }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		defer func() {
			signal.Stop(caught)
			os.Args, flag.CommandLine = oldArgs, oldFlags
		}()
		for limit := time.Now().Add(20 * time.Second); ; {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if time.Now().After(limit) {
				t.Fatal("the agent did not end after SIGTERM")
			}
		}
	}
	t.Cleanup(stop)
	return stop
}

// socketDir is short enough for a Unix socket in it.
func socketDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "ga")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func unixClient(path string) *http.Client {
	return transport.HTTPClient(func(ctx context.Context) (net.Conn, error) { return transport.Dial(ctx, "unix:"+path) })
}

func waitHealthy(t *testing.T, hc *http.Client) {
	t.Helper()
	var last error
	for limit := time.Now().Add(20 * time.Second); time.Now().Before(limit); time.Sleep(5 * time.Millisecond) {
		resp, err := hc.Get("http://guest/healthz")
		if last = err; err != nil {
			continue
		}
		var got map[string]string
		err = json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if err != nil || got["status"] != "ok" || got["version"] != version.Version {
			t.Fatalf("healthz: %v, %v", got, err)
		}
		return
	}
	t.Fatalf("the agent does not answer: %v", last)
}

func execShell(t *testing.T, hc *http.Client, shell string) proto.ExecResult {
	t.Helper()
	b, err := json.Marshal(proto.ExecRequest{Shell: shell})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Post("http://guest/v1/exec", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res proto.ExecResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || resp.StatusCode != http.StatusOK || res.ExitCode != 0 {
		t.Fatalf("%s: %s %+v %v", shell, resp.Status, res, err)
	}
	return res
}

// The agent as a node starts it in dev: control and preview on Unix sockets, and
// the egress forwarder, whose address the commands get.
func TestAgentServes(t *testing.T) {
	dir, root := socketDir(t), t.TempDir()
	control, preview, upstream := filepath.Join(dir, "c"), filepath.Join(dir, "p"), filepath.Join(dir, "u")
	proxy, err := net.Listen("unix", upstream)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			b := make([]byte, 4)
			_, _ = io.ReadFull(c, b)
			_, _ = c.Write(bytes.ToUpper(b))
			c.Close()
		}
	}()
	stop := startAgent(t, "-control", "unix:"+control, "-preview", "unix:"+preview, "-root", root, "-state-dir", filepath.Join(dir, "state"),
		"-egress-listen", "tcp:127.0.0.1:0", "-egress-upstream", "unix:"+upstream, "-shared-host")
	hc := unixClient(control)
	waitHealthy(t, hc)

	execShell(t, hc, "echo hi > made")
	if b, err := os.ReadFile(filepath.Join(root, "made")); err != nil || string(b) != "hi\n" {
		t.Errorf("a command runs in the root: %q, %v", b, err)
	}
	// What a command sends to its proxy comes out at the upstream address.
	addr, ok := strings.CutPrefix(strings.TrimSpace(execShell(t, hc, "echo $HTTP_PROXY").Stdout), "http://127.0.0.1:")
	if !ok {
		t.Fatalf("no proxy for the commands: %q", addr)
	}
	c, err := net.Dial("tcp", "127.0.0.1:"+addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(c, "ping")
	if b, err := io.ReadAll(c); err != nil || string(b) != "PING" {
		t.Errorf("through the forwarder: %q, %v", b, err)
	}

	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "page "+r.URL.Path) }))
	defer web.Close()
	u, _ := url.Parse(web.URL)
	req, _ := http.NewRequest(http.MethodGet, "http://guest/x", nil)
	req.Header.Set(proto.HeaderPreviewPort, u.Port())
	pc := unixClient(preview)
	resp, err := pc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "page /x" {
		t.Errorf("preview: %q", b)
	}

	hc.CloseIdleConnections()
	pc.CloseIdleConnections()
	stop()
	for _, s := range []string{control, preview} {
		if c, err := net.Dial("unix", s); err == nil {
			c.Close()
			t.Errorf("%s still answers after the end", s)
		}
	}
	if c, err := net.Dial("tcp", "127.0.0.1:"+addr); err == nil {
		c.Close()
		t.Error("the forwarder still answers after the end")
	}
}

func TestAgentWithoutPreview(t *testing.T) {
	control := filepath.Join(socketDir(t), "c")
	startAgent(t, "-control", "unix:"+control, "-preview", "", "-root", t.TempDir())
	hc := unixClient(control)
	defer hc.CloseIdleConnections()
	waitHealthy(t, hc)
	// Without -egress-listen the agent gives the commands no proxy of its own.
	if out := execShell(t, hc, "echo $HTTP_PROXY").Stdout; strings.TrimSpace(out) != os.Getenv("HTTP_PROXY") {
		t.Errorf("proxy %q", out)
	}
}

func TestAgentVersion(t *testing.T) {
	out, err := agentCmd(t, "-version").Output()
	if err != nil || string(out) != "guest-agent "+version.Version+"\n" {
		t.Errorf("%q, %v", out, err)
	}
}

// An agent that cannot listen ends and says so: it must not look alive.
func TestAgentRefusesToStart(t *testing.T) {
	dir := socketDir(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	control := "unix:" + filepath.Join(dir, "c")
	for name, tc := range map[string]struct {
		args []string
		says string
	}{
		"a forwarder not on TCP":      {[]string{"-control", control, "-egress-listen", "unix:" + filepath.Join(dir, "e")}, "want tcp:HOST:PORT"},
		"a taken forwarder address":   {[]string{"-control", control, "-egress-listen", "tcp:" + taken.Addr().String()}, "address already in use"},
		"a taken control address":     {[]string{"-control", "tcp:" + taken.Addr().String(), "-preview", ""}, "address already in use"},
		"an address without a kind":   {[]string{"-control", "nothing"}, "msg=listen"},
		"a state directory in a file": {[]string{"-control", control, "-state-dir", filepath.Join(os.Args[0], "state")}, "msg=init"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := agentCmd(t, append(tc.args, "-root", dir)...).CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(string(out), tc.says) {
				t.Errorf("%v: %s\nwant %q", err, out, tc.says)
			}
		})
	}
}

// In a VM the forwarder is on unless it was turned off by hand: "" that was
// given is not the default "".
func TestFlagWasSet(t *testing.T) {
	old := flag.CommandLine
	t.Cleanup(func() { flag.CommandLine = old })
	flag.CommandLine = flag.NewFlagSet("guest-agent", flag.PanicOnError)
	flag.String("egress-listen", "", "")
	flag.String("root", "/", "")
	if err := flag.CommandLine.Parse([]string{"-egress-listen", ""}); err != nil {
		t.Fatal(err)
	}
	if !flagWasSet("egress-listen") || flagWasSet("root") {
		t.Errorf("egress-listen %v, root %v", flagWasSet("egress-listen"), flagWasSet("root"))
	}
}

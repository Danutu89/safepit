//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// What the sandboxes of these tests hold, and no file of the node may show.
const (
	restartEnvValue    = "restart-test-env-value"
	restartHeaderValue = "restart-test-header-value"
)

// TestSafepitHelper is `sp <args>` as a process of its own.
func TestSafepitHelper(t *testing.T) {
	raw := os.Getenv("SAFEPIT_TEST_ARGS")
	if raw == "" {
		t.Skip("helper process of startNodeProcess")
	}
	os.Args = append([]string{"safepit"}, strings.Split(raw, "\n")...)
	spCommand = func(program string, args []string) (*exec.Cmd, error) {
		if program != "" {
			return exec.Command(program, args...), nil
		}
		return helperCommand(args)
	}
	main()
	os.Exit(0)
}

var testBinary = os.Args[0]

// helperCommand is `sp <args>` as a process of its own.
func helperCommand(args []string) (*exec.Cmd, error) {
	c := exec.Command(testBinary, "-test.run=^TestSafepitHelper$")
	c.Env = append(os.Environ(), "SAFEPIT_TEST_ARGS="+strings.Join(args, "\n"))
	return c, nil
}

// TestGetHelper is a program in the sandbox that uses the egress proxy, also
// for a server on this machine, which Go's default proxy settings do not.
func TestGetHelper(t *testing.T) {
	target := os.Getenv("SAFEPIT_TEST_GET")
	if target == "" {
		t.Skip("helper process of TestHibernatedSandboxSurvivesItsNodesProcess")
	}
	proxy, err := url.Parse(os.Getenv("HTTP_PROXY"))
	if err != nil || proxy.Host == "" {
		t.Fatalf("no proxy: %v", err)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 10 * time.Second}
	resp, err := hc.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	fmt.Printf("%d %s", resp.StatusCode, b)
	os.Exit(0)
}

// A nodeProcess is a joined node that a signal can end.
type nodeProcess struct {
	cmd  *exec.Cmd
	log  bytes.Buffer // read it only after stop
	done chan struct{}
}

func startNodeProcess(t *testing.T, gw *app.App, dir string) *nodeProcess {
	t.Helper()
	p := &nodeProcess{done: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], "-test.run=^TestSafepitHelper$")
	args := []string{"join", gw.URL, "--id", "node1", "--runtime", "local",
		"--data-dir", filepath.Join(dir, "data"), "--idle-timeout", "300ms", "--hibernate-after", "1ms"}
	p.cmd.Env = append(os.Environ(),
		"SAFEPIT_JOIN_TOKEN="+gw.JoinToken,
		"TMPDIR="+dir, // what kill -9 leaves goes with the test
		"SAFEPIT_TEST_ARGS="+strings.Join(args, "\n"))
	p.cmd.Stdout, p.cmd.Stderr = &p.log, &p.log
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		p.stop(t, syscall.SIGKILL)
		if t.Failed() {
			t.Logf("node's log:\n%s", p.log.Bytes())
		}
	})
	return p
}

func (p *nodeProcess) stop(t *testing.T, sig os.Signal) {
	t.Helper()
	p.cmd.Process.Signal(sig) // fails when it has ended already
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		p.cmd.Process.Kill()
		t.Fatalf("the node did not end after %v", sig)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
	}
}

// A hibernated sandbox is still there after its node's process ended, also by
// kill -9, with its files, its env and the credentials the proxy injects for
// it. One that expired meanwhile goes, with what it had on disk. Real processes
// and the real tunnel; the runtime is the local one, without isolation.
func TestHibernatedSandboxSurvivesItsNodesProcess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") == restartHeaderValue {
			io.WriteString(w, "credential injected")
		}
	}))
	t.Cleanup(upstream.Close) // after the parallel subtests

	for name, sig := range map[string]os.Signal{"SIGTERM": syscall.SIGTERM, "kill -9": syscall.SIGKILL} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testNodeProcessRestart(t, upstream.URL, sig)
		})
	}
}

func testNodeProcessRestart(t *testing.T, upstream string, sig os.Signal) {
	ctx := t.Context()
	// Short: the paths of the sandboxes' sockets fit in 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	data := filepath.Join(dir, "data")
	gw, err := app.Start(context.Background(), app.Config{
		Role: "gateway", Listen: "127.0.0.1:0", DataDir: filepath.Join(dir, "gw"), Store: "memory",
		ReaperInterval: 50 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gw.Close() })
	key, err := gw.Gateway.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(client.Config{BaseURL: gw.URL, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}

	state := func(id string) string {
		t.Helper()
		sb, err := c.GetSandbox(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return sb.State
	}
	run := func(id, shell string) string {
		t.Helper()
		res, err := c.Exec(ctx, id, proto.ExecRequest{Shell: shell, TimeoutMs: 20000})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", shell, res, err)
		}
		return res.Stdout
	}
	create := func() string {
		t.Helper()
		sb, err := c.CreateSandbox(ctx, proto.CreateSandboxRequest{
			Env: map[string]string{"RESTART_ENV": restartEnvValue},
			Egress: &proto.EgressPolicy{
				AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool),
				Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Api-Key", Value: restartHeaderValue, AllowHTTP: true}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return sb.ID
	}
	leftOf := func(id string) {
		t.Helper()
		filepath.WalkDir(data, func(path string, _ fs.DirEntry, _ error) error {
			if strings.Contains(path, id) {
				t.Errorf("still on disk: %s", path)
			}
			return nil
		})
	}
	get := "SAFEPIT_TEST_GET=" + upstream + " " + os.Args[0] + " -test.run='^TestGetHelper$'"

	node := startNodeProcess(t, gw, dir)
	eventually(t, "the node joined", func() bool {
		nodes, err := gw.Store.ListNodes(ctx)
		return err == nil && len(nodes) == 1
	})
	kept, expired := create(), create()
	run(kept, `echo "kept $RESTART_ENV" > note`)
	if out := run(kept, get); out != "200 credential injected" {
		t.Fatalf("before the restart: %q", out)
	}
	for _, id := range []string{kept, expired} {
		eventually(t, id+" hibernated", func() bool { return state(id) == proto.StateHibernated })
	}
	checkRecordsAreSecret(t, data, kept, expired)

	node.stop(t, sig)
	past := time.Now().Add(-time.Second)
	if err := gw.Store.SetSandboxExpiry(ctx, expired, &past); err != nil {
		t.Fatal(err)
	}
	startNodeProcess(t, gw, dir)

	// The exec wakes it. Until the node is back the gateway says so.
	eventually(t, "the sandbox resumed", func() bool {
		_, err := c.Exec(ctx, kept, proto.ExecRequest{Shell: "true"})
		var ae *client.APIError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusGone {
			t.Fatalf("lost: %v", err)
		}
		return err == nil
	})
	want := "kept " + restartEnvValue + "\n" + restartEnvValue + "\n"
	if out := run(kept, `cat note; echo "$RESTART_ENV"`); out != want {
		t.Errorf("file and env after the restart: %q", out)
	}
	if out := run(kept, get); out != "200 credential injected" {
		t.Errorf("egress after the restart: %q", out)
	}
	eventually(t, "the expired sandbox gone", func() bool {
		_, err := c.GetSandbox(ctx, expired)
		var ae *client.APIError
		return errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound
	})
	leftOf(expired)
	// It hibernates again like any other, and stays deleted.
	eventually(t, "hibernated again", func() bool { return state(kept) == proto.StateHibernated })
	if err := c.DeleteSandbox(ctx, kept); err != nil {
		t.Fatal(err)
	}
	leftOf(kept)
}

// checkRecordsAreSecret looks for what the sandboxes hold, plain or in base64,
// in what the node wrote about them.
func checkRecordsAreSecret(t *testing.T, data string, ids ...string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(data, "hibernated", "*.rec"))
	if len(files) != len(ids) {
		t.Fatalf("records: %v, want those of %v", files, ids)
	}
	for _, f := range append(files, filepath.Join(data, "hibernate-key")) {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has the mode %v", f, info.Mode())
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{restartEnvValue, restartHeaderValue, "RESTART_ENV", "X-Api-Key"} {
			if bytes.Contains(b, []byte(s)) || bytes.Contains(b, []byte(base64.RawStdEncoding.EncodeToString([]byte(s)))) {
				t.Errorf("%s holds %q in clear", f, s)
			}
		}
	}
}

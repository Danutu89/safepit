package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startServerProcess runs `sp server args...` and returns the gateway URL and
// the API key it prints.
func startServerProcess(t *testing.T, args ...string) (gateway, apiKey string) {
	t.Helper()
	home := t.TempDir()
	raw, _ := json.Marshal(append([]string{"server", "--runtime=local", "--data-dir", filepath.Join(home, "data")}, args...))
	c := exec.Command(os.Args[0], "-test.run=^TestUsageHelper$")
	c.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(raw), "HOME="+home, "XDG_CONFIG_HOME="+home)
	out, err := c.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	// Only the start is limited: the server lives as long as the test.
	limit := time.AfterFunc(30*time.Second, func() { c.Process.Kill() })
	drained := make(chan struct{})
	t.Cleanup(func() {
		c.Process.Signal(syscall.SIGTERM)
		<-drained
		c.Wait()
	})
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if _, u, ok := strings.Cut(sc.Text(), ": gateway on "); ok {
			gateway = u
		}
		if _, k, ok := strings.Cut(sc.Text(), "API key:   "); ok && gateway != "" {
			limit.Stop()
			go func() {
				defer close(drained)
				for sc.Scan() {
				}
			}()
			return gateway, k
		}
	}
	close(drained)
	t.Fatal("the server printed no gateway URL and API key")
	return "", ""
}

// The printed URL is the one people paste in `sp login`, `sp join` and
// curl, and the one preview URLs take the port from: it must work.
func TestServerPrintsWorkingURL(t *testing.T) {
	listens := []string{"127.0.0.1:0"}
	if ln, err := net.Listen("tcp", "[::1]:0"); err == nil {
		addr := ln.Addr().String()
		ln.Close()
		listens = append(listens, "[::1]:0", addr)
	}
	for _, listen := range listens {
		t.Run(listen, func(t *testing.T) {
			got, _ := startServerProcess(t, "--listen="+listen)
			u, err := url.Parse(got)
			if err != nil || u.Port() == "" || u.Port() == "0" {
				t.Fatalf("printed %q (%v)", got, err)
			}
			resp, err := http.Get(got + "/healthz")
			if err != nil {
				t.Fatalf("printed %q, which doesn't answer: %v", got, err)
			}
			resp.Body.Close()
		})
	}
}

func TestDefaultPublicURL(t *testing.T) {
	for listen, want := range map[string]string{
		":8080":           "http://localhost:8080",
		"0.0.0.0:8080":    "http://localhost:8080",
		"[::]:8080":       "http://localhost:8080",
		"127.0.0.1:8080":  "http://localhost:8080",
		"localhost:8080":  "http://localhost:8080",
		"[::1]:8080":      "http://localhost:8080",
		"127.0.0.1:http":  "",
		"127.0.0.1:0":     "",
		":0":              "",
		"127.0.0.2:8080":  "",
		"10.0.0.5:8080":   "",
		"[fd00::1]:8080":  "",
		"node-1.lan:8080": "",
		"8080":            "",
		"":                "",
	} {
		if got := defaultPublicURL("http", listen); got != want {
			t.Errorf("%q: %q, want %q", listen, got, want)
		}
	}
}

func TestLocalhostReaches(t *testing.T) {
	v4 := []string{"127.0.0.1"}
	both := []string{"127.0.0.1", "::1"}
	for _, tc := range []struct {
		listen string
		addrs  []string
		err    error
		want   bool
	}{
		{"[::1]:8080", both, nil, true},
		{"[::1]:8080", v4, nil, false},
		{"[::1]:8080", nil, errors.New("no such host"), false},
		{"127.0.0.1:8080", v4, nil, true},
		{":8080", nil, errors.New("no such host"), true},
		{"[::]:8080", v4, nil, true},
	} {
		lookup := func(context.Context, string) ([]string, error) { return tc.addrs, tc.err }
		if got := localhostReaches(tc.listen, lookup); got != tc.want {
			t.Errorf("%s with localhost %v (%v): %v", tc.listen, tc.addrs, tc.err, got)
		}
	}
}

// Neither the error nor the "joined" line may show it, and it isn't used: the
// join token takes the Authorization header.
func TestJoinRefusesPasswordInURL(t *testing.T) {
	for _, args := range [][]string{
		{"join", "http://user:hunter2secret@127.0.0.1:1"},
		{"join", "http://user:hunter2secret@127.0.0.1:x"},
		{"server", "--role=node", "--gateway-url=http://user:hunter2secret@127.0.0.1:x"},
	} {
		raw, _ := json.Marshal(args)
		home := t.TempDir()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageHelper$")
		c.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(raw), "HOME="+home, "XDG_CONFIG_HOME="+home,
			"SAFEPIT_DATA_DIR="+filepath.Join(home, "data"), "SAFEPIT_JOIN_TOKEN=test-join")
		b, err := c.CombinedOutput()
		cancel()
		if err == nil || strings.Contains(string(b), "hunter2secret") || !strings.Contains(string(b), "gateway URL: invalid URL") {
			t.Errorf("%q: %v: %s", args[0], err, b)
		}
	}
}

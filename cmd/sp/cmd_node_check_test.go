package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/entrycheck"
	"github.com/Danutu89/safepit/internal/snapshot/snaptest"
)

// checkHost lets the runtime local pass, and has the test read no file of the
// machine it runs on.
func checkHost(t *testing.T) (dataDir, gateway string) {
	t.Helper()
	entryAllowsLocal, nodeEnvFile, portTime, diskBytes = true, filepath.Join(t.TempDir(), "node.env"), 50*time.Millisecond, 8<<20
	t.Cleanup(func() {
		entryAllowsLocal, nodeEnvFile, portTime, diskBytes = false, "/etc/safepit/node.env", 8*time.Second, 1<<30
	})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gw.Close)
	return t.TempDir(), gw.URL
}

func nodeCheck(t *testing.T, args ...string) (entrycheck.Result, string, error) {
	t.Helper()
	out, errOut, err := runCLI(t, "", func() error { return cmdNode(append([]string{"check", "--json", "--runtime=local"}, args...)) })
	var res entrycheck.Result
	if out != "" {
		if jerr := json.Unmarshal([]byte(out), &res); jerr != nil {
			t.Fatalf("%v in %s", jerr, out)
		}
	}
	return res, errOut, err
}

func statusOf(res entrycheck.Result, name string) string {
	for _, c := range res.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return ""
}

func TestNodeCheckShort(t *testing.T) {
	dir, gw := checkHost(t)
	res, out, err := nodeCheck(t, "--entry-check=short", "--data-dir="+dir, "--sandboxes=5", "--min-disk=0", "--max-distance=1m", gw)
	if err != nil || !res.Passed || res.Level != entrycheck.Short || statusOf(res, "sandboxes") != entrycheck.OK {
		t.Fatalf("%v\n%s", err, out)
	}
	if saved, err := entrycheck.Load(dir); err != nil || saved.Covers(entrycheck.Short, entrycheck.Machine(), "local", "") != nil {
		t.Fatalf("recorded: %+v %v", saved, err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 1 {
		t.Fatalf("the test left %v %v", left, err)
	}

	// Slow and far away is told, and doesn't close the machine of a customer.
	res, out, err = nodeCheck(t, "--entry-check=short", "--data-dir="+dir, "--sandboxes=1", "--min-disk=100000000", "--max-distance=1ns", gw)
	if err != nil || statusOf(res, "disk") != entrycheck.Warn || statusOf(res, "gateway") != entrycheck.Warn {
		t.Fatalf("%v\n%s", err, out)
	}
	// One that can't get to its gateway stays closed.
	res, out, err = nodeCheck(t, "--entry-check=short", "--data-dir="+dir, "--sandboxes=1", "http://127.0.0.1:1")
	if err == nil || res.Passed || !strings.Contains(err.Error(), "did not pass (gateway)") {
		t.Fatalf("%v\n%s", err, out)
	}
	if saved, _ := entrycheck.Load(dir); saved.Passed {
		t.Fatal("the pass from before is still on record")
	}
}

func TestNodeCheckFull(t *testing.T) {
	dir, gw := checkHost(t)
	b := snaptest.New(t)
	b.Put("fleet/of-somebody", []byte("keep"))
	check := func(more ...string) (entrycheck.Result, string, error) {
		return nodeCheck(t, append(append([]string{"--data-dir=" + dir, "--sandboxes=2", "--min-disk=0", "--min-port=0", "--max-distance=1m",
			"--snapshots=s3://b/fleet?endpoint=" + url.QueryEscape(b.URL)}, more...), gw)...)
	}
	var slept atomic.Bool
	b.Before(func(method, key string) bool {
		if method == http.MethodPut && !strings.HasPrefix(key, "fleet/node-check/") {
			t.Errorf("the test writes %s", key)
		}
		if method == http.MethodPut && !strings.Contains(key, "/port/") {
			slept.Store(true)
		}
		return true
	})
	res, out, err := check()
	if err != nil || !res.Passed || res.Level != entrycheck.Full || res.PortMbps <= 0 {
		t.Fatalf("%v %+v\n%s", err, res, out)
	}
	if !slept.Load() {
		t.Error("the sandboxes did not sleep in the bucket")
	}
	if keys := b.Keys(""); !slices.Equal(keys, []string{"fleet/of-somebody"}) {
		t.Errorf("in the bucket: %v", keys)
	}

	// Each of them closes a node for everybody's sandboxes.
	for name, c := range map[string]struct{ arg, what string }{
		"slow disk":         {"--min-disk=100000000", "disk"},
		"slow port":         {"--min-port=100000000", "port"},
		"far away":          {"--max-distance=1ns", "gateway, s3"},
		"another CPU group": {"--cpu-group=T2", "cpu"},
		"no bucket":         {"--snapshots=", "s3"},
	} {
		res, out, err := check(c.arg)
		if err == nil || res.Passed || !strings.Contains(err.Error(), "did not pass ("+c.what+")") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
	// So does a sandbox that doesn't come back. The bucket takes everything, and
	// then has lost what they sleep in.
	b.Before(func(method, key string) bool { return method != http.MethodGet || strings.Contains(key, "/port/") })
	res, out, err = check()
	if err == nil || res.Passed || !strings.Contains(err.Error(), "did not pass (sandboxes)") {
		t.Errorf("lost sandboxes: %v\n%s", err, out)
	}
}

func TestNodeCheckRefusesLocal(t *testing.T) {
	dir, gw := checkHost(t)
	entryAllowsLocal = false
	res, _, err := nodeCheck(t, "--entry-check=short", "--data-dir="+dir, gw)
	if err == nil || res.Passed || statusOf(res, "sandboxes") != entrycheck.Fail {
		t.Fatalf("local passed: %+v %v", res, err)
	}
}

func TestNodeCheckReadsItsUnit(t *testing.T) {
	dir, gw := checkHost(t)
	env := "# a comment\nSAFEPIT_GATEWAY_URL=" + gw + "\nSAFEPIT_JOIN_TOKEN=for-the-unit-only\nSAFEPIT_DATA_DIR=\"" + dir + "\"\nSAFEPIT_RUNTIME=local\nSAFEPIT_NODE_ID=\n" +
		"SAFEPIT_SNAPSHOTS=\nSAFEPIT_EXTRA_ARGS=--entry-check=short --keep-memory=300 --shutdown-timeout=5s\n"
	if err := os.WriteFile(nodeEnvFile, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"SAFEPIT_GATEWAY_URL", "SAFEPIT_DATA_DIR", "SAFEPIT_RUNTIME", "SAFEPIT_NODE_ID", "SAFEPIT_SNAPSHOTS", "SAFEPIT_EXTRA_ARGS", "SAFEPIT_JOIN_TOKEN"} {
		t.Setenv(name, "") // put back after the test
		os.Unsetenv(name)
	}
	out, _, err := runCLI(t, "", func() error { return cmdNode([]string{"check", gw, "--sandboxes=1", "--min-disk=0"}) })
	if err != nil || !strings.Contains(out, "entry test (short)") || !strings.Contains(out, gw+" is ") {
		t.Fatalf("%v\n%s", err, out)
	}
	if os.Getenv("SAFEPIT_JOIN_TOKEN") != "" {
		t.Error("the join token got into the environment of the test")
	}
	for _, arg := range []string{"--env-file=/nowhere/node.env", "--entry-check=half", "--at-once=0", "--sandboxes=-1", "--data-dir=/nowhere/else"} {
		if _, _, err := runCLI(t, "", func() error { return cmdNode([]string{"check", arg}) }); err == nil {
			t.Errorf("%s was taken", arg)
		}
	}
}

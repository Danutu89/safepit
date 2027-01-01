package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// `sp server` and `sp join` end with an error that names the flag when a
// number or a duration is negative.
func TestNegativeFlagsAreRefused(t *testing.T) {
	server := []string{"server", "--role=gateway", "--listen=127.0.0.1:0", "--store=memory"}
	join := []string{"join", "http://127.0.0.1:1", "--runtime=local"}
	for _, tc := range []struct {
		cmd  []string
		flag string
	}{
		{server, "--join-token-ttl=-1h"},
		{server, "--max-sandboxes-per-owner=-1"},
		{server, "--reaper-interval=-1s"},
		{server, "--history-retention=-1h"},
		{server, "--node-token-ttl=-1h"},
		{server, "--capacity=-1"},
		{server, "--keep-memory=-1"},
		{server, "--keep-cpus=-1"},
		{server, "--keep-disk=-1"},
		{server, "--memory-overcommit=-0.5"},
		{server, "--cpu-overcommit=-1"},
		{server, "--port-speed=-1"},
		{server, "--idle-timeout=-1s"},
		{server, "--hibernate-after=-1s"},
		{server, "--shutdown-timeout=-1s"},
		{server, "--drain-delay=-1s"},
		{server, "--drain-timeout=-1s"},
		{server, "--boot-timeout=-1s"},
		{server, "--restore-concurrency=-1"},
		{server, "--ready-vms=-1"},
		{server, "--ready-vms-memory=-1"},
		{server, "--live-resize-vcpus-max=-1"},
		{server, "--live-resize-memory-max=-1"},
		{join, "--capacity=-1"},
		{join, "--keep-memory=-1"},
		{join, "--keep-cpus=-1"},
		{join, "--keep-disk=-1"},
		{join, "--memory-overcommit=-0.5"},
		{join, "--cpu-overcommit=-1"},
		{join, "--port-speed=-1"},
		{join, "--idle-timeout=-1s"},
		{join, "--hibernate-after=-1s"},
		{join, "--shutdown-timeout=-1s"},
		{join, "--boot-timeout=-1s"},
		{join, "--restore-concurrency=-1"},
		{join, "--ready-vms=-1"},
		{join, "--ready-vms-memory=-1"},
		{join, "--live-resize-vcpus-max=-1"},
		{join, "--live-resize-memory-max=-1"},
	} {
		t.Run(tc.cmd[0]+" "+tc.flag, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			dir := t.TempDir()
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSafepitHelper$")
			args := append(append([]string{}, tc.cmd...), "--data-dir="+dir, tc.flag)
			c.Env = append(os.Environ(), "HOME="+dir, "TMPDIR="+dir, "SAFEPIT_JOIN_TOKEN=jt", "SAFEPIT_TEST_ARGS="+strings.Join(args, "\n"))
			out, err := c.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatal("it started")
			}
			name, _, _ := strings.Cut(tc.flag, "=")
			if c.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), "sp: "+name+" -") {
				t.Errorf("%v, want exit status 1 and an error about %s; output:\n%s", err, name, out)
			}
		})
	}
}

// A retention too short to be meant is refused: what it deletes is gone.
func TestShortHistoryRetentionIsRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSafepitHelper$")
	c.Env = append(os.Environ(), "HOME="+dir, "TMPDIR="+dir, "SAFEPIT_TEST_ARGS="+strings.Join(
		[]string{"server", "--role=gateway", "--listen=127.0.0.1:0", "--store=memory", "--data-dir=" + dir, "--history-retention=90m"}, "\n"))
	out, err := c.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal("it started")
	}
	if c.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), "--history-retention 1h30m0s: must be at least 24h") {
		t.Errorf("%v; output:\n%s", err, out)
	}
}

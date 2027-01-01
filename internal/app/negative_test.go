package app

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/node"
)

// A negative number or duration would turn a protection off without a word,
// so it stops the start before anything is made in the data dir.
func TestStartRefusesNegativeValues(t *testing.T) {
	for _, tc := range []struct {
		want string
		cfg  Config
	}{
		{"--join-token-ttl -1h0m0s", Config{JoinTokenTTL: -time.Hour}},
		{"--max-sandboxes-per-owner -1", Config{MaxSandboxesPerOwner: -1}},
		{"--reaper-interval -1ns", Config{ReaperInterval: -1}},
		{"--node-token-ttl -1h0m0s", Config{NodeTokenTTL: -time.Hour}},
		{"--capacity -1", Config{Capacity: -1}},
		{"--keep-memory -1", Config{Resources: node.ResourceSettings{KeepMemoryMiB: -1}}},
		{"--keep-cpus -1", Config{Resources: node.ResourceSettings{KeepCPUs: -1}}},
		{"--keep-disk -1", Config{Resources: node.ResourceSettings{KeepDiskMiB: -1}}},
		{"--memory-overcommit NaN", Config{Resources: node.ResourceSettings{MemoryOvercommit: math.NaN()}}},
		{"--memory-overcommit 1001", Config{Resources: node.ResourceSettings{MemoryOvercommit: 1001}}},
		{"--cpu-overcommit -1", Config{Resources: node.ResourceSettings{CPUOvercommit: -1}}},
		{"--port-speed -1", Config{Resources: node.ResourceSettings{PortMbps: -1}}},
		{"--idle-timeout -1s", Config{IdleTimeout: -time.Second}},
		{"--hibernate-after -1s", Config{HibernateAfter: -time.Second}},
		{"--boot-timeout -1s", Config{BootTimeout: -time.Second}},
		{"--restore-concurrency -1", Config{RestoreConcurrency: -1}},
		{"--ready-vms -1", Config{ReadyVMs: -1}},
		{"--ready-vms-memory -1", Config{ReadyVMsMemory: -1}},
		{"--live-resize-vcpus-max -1", Config{LiveResizeVCPUs: -1}},
		{"--live-resize-memory-max -1", Config{LiveResizeMemory: -1}},
	} {
		t.Run(tc.want, func(t *testing.T) {
			dir := t.TempDir()
			tc.cfg.Role, tc.cfg.DataDir, tc.cfg.Store = "gateway", dir, "sqlite"
			a, err := Start(t.Context(), tc.cfg)
			if err == nil {
				a.Close()
				t.Fatal("started")
			}
			if !strings.HasPrefix(err.Error(), tc.want+": ") {
				t.Errorf("%q does not say %q", err, tc.want)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
				t.Errorf("left in the data dir: %v", left)
			}
		})
	}
}

// Zero keeps its meaning for each of them, on a gateway with its own node.
func TestStartAcceptsZeroValues(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sp") // short: the sandboxes have sockets in it
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	a, err := Start(t.Context(), Config{Role: "all", DataDir: dir, Store: "sqlite", Runtime: "local"})
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
}

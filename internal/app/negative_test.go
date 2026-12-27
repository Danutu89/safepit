package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		{"--idle-timeout -1s", Config{IdleTimeout: -time.Second}},
		{"--hibernate-after -1s", Config{HibernateAfter: -time.Second}},
		{"--boot-timeout -1s", Config{BootTimeout: -time.Second}},
		{"--restore-concurrency -1", Config{RestoreConcurrency: -1}},
		{"--ready-vms -1", Config{ReadyVMs: -1}},
		{"--ready-vms-memory -1", Config{ReadyVMsMemory: -1}},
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

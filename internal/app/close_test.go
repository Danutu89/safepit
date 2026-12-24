package app

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// Close releases the database (file handles, Postgres connections), and the
// servers do not keep idle client connections forever.
func TestCloseReleasesStore(t *testing.T) {
	dir := t.TempDir()
	a, err := Start(t.Context(), Config{
		Role: "all", Runtime: "local", Domain: "safepit-test.local", DataDir: dir,
		Store: "sqlite:" + filepath.Join(dir, "safepit.db"), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.srv.IdleTimeout <= 0 {
		t.Error("the gateway keeps idle connections open forever")
	}
	if _, err := a.Store.ListNodes(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if _, err := a.Store.ListNodes(t.Context()); err == nil {
		t.Error("the store is still open after Close")
	}
}

// A node that can't listen gives back its runtime: the files, and for
// Firecracker and gVisor the lock on the data directory.
func TestFailedNodeStartClosesTheRuntime(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp) // where the local runtime keeps its sandboxes
	a, err := Start(t.Context(), Config{
		Role: "node", Runtime: "local", DataDir: t.TempDir(), GatewayURL: "http://127.0.0.1:1", JoinToken: "x",
		AdvertiseURL: "http://" + busy.Addr().String(), Listen: busy.Addr().String(),
		Logger: slog.New(slog.DiscardHandler),
	})
	if err == nil {
		a.Close()
		t.Fatal("started on a port that is taken")
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("left by the runtime: %v (%v)", left, err)
	}
}

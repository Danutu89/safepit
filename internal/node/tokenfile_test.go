package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/runtime"
)

func TestNodeTokenFileBindingAndMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node-token")
	if err := saveNodeToken(path, "https://gw.example.com/", "node1", "spn_secret"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("node-token mode = %v, want 0600", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	var raw map[string]string
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("node-token is not json: %v", err)
	}
	if raw["gateway_url"] != "https://gw.example.com" || raw["node_id"] != "node1" || raw["token"] != "spn_secret" {
		t.Fatalf("node-token content = %v", raw)
	}

	got, err := loadNodeToken(path, "https://gw.example.com", "node1")
	if err != nil || got != "spn_secret" {
		t.Fatalf("load = %q, %v", got, err)
	}
	// Bound to gateway URL and node id.
	if got, err := loadNodeToken(path, "https://other.example.com", "node1"); err != nil || got != "" {
		t.Fatalf("foreign gateway URL loaded token: %q, %v", got, err)
	}
	if got, err := loadNodeToken(path, "https://gw.example.com", "node2"); err != nil || got != "" {
		t.Fatalf("foreign node id loaded token: %q, %v", got, err)
	}
	// Missing file is not an error.
	if got, err := loadNodeToken(filepath.Join(dir, "absent"), "https://gw.example.com", "node1"); err != nil || got != "" {
		t.Fatalf("missing file = %q, %v", got, err)
	}
	// Atomic write leaves no temp files behind.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "node-token" {
			t.Fatalf("unexpected leftover file %q", e.Name())
		}
	}
}

func TestJoinRemovesHalfWrittenTokenFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".node-token-123", "node-token.bak"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "n1", Runtime: rt, TokenPath: filepath.Join(dir, "node-token"), Logger: slog.New(slog.DiscardHandler)})
	defer n.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := n.Join(ctx, JoinConfig{GatewayURL: "http://127.0.0.1:1"}); err == nil {
		t.Fatal("joined a gateway that is not there")
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 1 || left[0].Name() != "node-token.bak" {
		t.Errorf("left after a crash: %v (%v)", left, err)
	}
}

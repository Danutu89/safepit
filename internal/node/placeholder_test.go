package node

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// However a sandbox gets a policy with a secret, its processes see the
// placeholder and never the value.
func TestPlaceholderInTheSandbox(t *testing.T) {
	base, err := os.MkdirTemp("", "spnode-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	rt, err := runtime.NewLocal(filepath.Join(base, "local"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(base, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "n1", Runtime: rt, Snapshots: snaps, HibernateAfter: time.Nanosecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { n.Close() })
	ts := httptest.NewServer(n.Handler())
	defer ts.Close()

	ctx := context.Background()
	with := func(env map[string]string) *proto.EgressPolicy {
		return &proto.EgressPolicy{AllowDomains: []string{"x.org"}, Credentials: []proto.Credential{
			{Domain: "x.org", Header: "X-Key", Value: "find-me", Env: env},
			{Domain: "y.org", Header: "X-Key", Value: "find-me"},
		}}
	}
	policy := with(map[string]string{"KEY": "sp-proxy-managed", "KEY2": "sp-proxy-managed"})
	seen := func(id, want string) {
		t.Helper()
		g := &guest.Client{Base: ts.URL + "/internal/v1/sandboxes/" + id + "/guest", HTTP: ts.Client()}
		res, err := g.Exec(ctx, proto.ExecRequest{Shell: `printf '%s|%s|%s|%s' "$KEY" "$KEY2" "$PORT" "$SAFEPIT_CA_CERT"; env | grep -c find-me`})
		if err != nil {
			t.Fatalf("exec %s: %v", id, err)
		}
		if res.Stdout != want+"0\n" {
			t.Errorf("%s sees %q, want %q", id, res.Stdout, want)
		}
	}
	const both = "sp-proxy-managed|sp-proxy-managed|8080|" + caCertPath

	port := map[string]string{"PORT": "8080"}
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Env: port, Egress: policy}); err != nil {
		t.Fatal(err)
	}
	seen("sb1", both)
	if len(port) != 1 {
		t.Errorf("the request was changed: %v", port)
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	seen("sb2", both)

	// Restored on another node, from a request that says it only in the policy.
	res, err := n.SnapshotForFork(ctx, "sb1", "sb3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{ID: "sb3", ManifestPrefix: res.ManifestPrefix, Env: port, Egress: policy}); err != nil {
		t.Fatal(err)
	}
	seen("sb3", both)

	// Given live, or to a copy, to one made without it. What the variable held
	// before is gone.
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb4", Env: map[string]string{"PORT": "8080", "KEY": "find-me-old"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.ForkAs(ctx, "sb4", proto.NodeForkRequest{NewID: "sb5", Egress: policy}); err != nil {
		t.Fatal(err)
	}
	seen("sb5", both)
	if err := n.SetEgress("sb4", *policy); err != nil {
		t.Fatal(err)
	}
	seen("sb4", both)
	hibernate(t, n, "sb4")
	if _, err := n.Resume(ctx, "sb4"); err != nil {
		t.Fatal(err)
	}
	seen("sb4", both)
}

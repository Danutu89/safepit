package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// Any gateway knows all of them, those that drain, and the nodes. A node doesn't.
func TestInstallation(t *testing.T) {
	gw, a := newServer(t, func(c *Config) { c.Role, c.openRuntime, c.HA, c.Instance = "gateway", nil, true, "gateway-1" })
	n, _ := newServer(t, func(c *Config) {
		c.Role, c.Store, c.NodeID, c.GatewayURL, c.JoinToken = "node", "", "n1", a.URL, a.JoinToken
	})
	cfg := gw.cfg
	cfg.Instance = "gateway-2"
	b, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	old, err := store.Open("sqlite:" + filepath.Join(gw.cfg.DataDir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	replicas, err := old.(store.ReplicaStore).ListReplicas(t.Context(), a.since.Add(-1))
	if err != nil || len(replicas) != 2 {
		t.Fatalf("replicas: %+v %v", replicas, err)
	}
	if err := old.(store.ReplicaStore).DrainReplica(t.Context(), b.Gateway.ReplicaID()); err != nil {
		t.Fatal(err)
	}

	in, err := ReadInstallation(t.Context(), gw.cfg.DataDir, "gateway-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Gateways) != 2 || len(in.Nodes) != 1 {
		t.Fatalf("%+v", in)
	}
	for i, want := range []GatewayStatus{{ID: a.Gateway.ReplicaID(), Instance: "gateway-1"}, {ID: b.Gateway.ReplicaID(), Instance: "gateway-2", Draining: true}} {
		got := in.Gateways[i]
		if got.ID != want.ID || got.Instance != want.Instance || got.Draining != want.Draining || got.Version != version.Version || got.Host == "" || got.Since.IsZero() {
			t.Errorf("gateway %d: %+v, want %+v", i, got, want)
		}
	}
	if nd := in.Nodes[0]; nd.ID != "n1" || nd.Version != version.Version || nd.State != "ready" {
		t.Errorf("node: %+v", nd)
	}
	if _, err := ReadInstallation(t.Context(), n.cfg.DataDir, "node"); err == nil || !strings.Contains(err.Error(), "gateway") {
		t.Errorf("asked a node: %v", err)
	}
}

// One on its own says itself which version it is.
func TestInstallationWithoutReplicas(t *testing.T) {
	s, _ := newServer(t, nil)
	in, err := ReadInstallation(t.Context(), s.cfg.DataDir, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Gateways) != 1 || in.Gateways[0].Version != version.Version || in.Gateways[0].Instance != "all" || len(in.Nodes) != 1 {
		t.Errorf("%+v", in)
	}
}

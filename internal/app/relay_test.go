package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/store"
)

// A relay between hosts that can't work is refused before anything is made.
func TestNetworkRelayFlagsRefused(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	const secret = "0123456789abcdef0123456789abcdef"
	const pg = "postgres://nobody@127.0.0.1:1/x"
	for name, c := range map[string]struct {
		cfg    Config
		secret string
		want   string
	}{
		"without --ha":        {Config{RelayListen: "10.0.0.1:7443", Store: pg}, secret, "--ha"},
		"SQLite":              {Config{RelayListen: "10.0.0.1:7443", Store: "sqlite", HA: true}, secret, "Postgres"},
		"advertise alone":     {Config{RelayAdvertise: "10.0.0.1:7443", Store: pg, HA: true}, secret, "--relay-listen"},
		"no port":             {Config{RelayListen: "10.0.0.1", Store: pg, HA: true}, secret, "host:port"},
		"wildcard":            {Config{RelayListen: ":7443", Store: pg, HA: true}, secret, "--relay-advertise"},
		"IPv6 wildcard":       {Config{RelayListen: "[::]:7443", Store: pg, HA: true}, secret, "--relay-advertise"},
		"advertised wildcard": {Config{RelayListen: ":7443", RelayAdvertise: "0.0.0.0:7443", Store: pg, HA: true}, secret, "--relay-advertise"},
		"no secret":           {Config{RelayListen: "10.0.0.1:7443", Store: pg, HA: true}, "", "SAFEPIT_CLUSTER_SECRET"},
		"short secret":        {Config{RelayListen: "10.0.0.1:7443", Store: pg, HA: true}, secret[:31], "at least 32"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if c.secret != "" {
				if err := os.WriteFile(filepath.Join(dir, "cluster-secret"), []byte(c.secret), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := filepath.Glob(filepath.Join(dir, "*"))
			c.cfg.Role, c.cfg.DataDir = "gateway", dir
			a, err := Start(t.Context(), c.cfg)
			if err == nil {
				a.Close()
				t.Fatal("started")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("%q does not say %q", err, c.want)
			}
			if c.secret != "" && strings.Contains(err.Error(), c.secret) {
				t.Errorf("the error shows the secret: %v", err)
			}
			if after, _ := filepath.Glob(filepath.Join(dir, "*")); len(after) != len(before) {
				t.Errorf("left in the data dir: %v", after)
			}
		})
	}
}

// A replica with another secret than those that run would take the join token
// away from them. Once none runs, the secret may be a new one.
func TestCheckSharedSecret(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	check := func(secret string) error { return checkSharedSecret(t.Context(), st, st, secret) }
	if err := check("one"); err != nil {
		t.Fatalf("empty database: %v", err)
	}
	enc, err := cluster.Encrypt("one", "token")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(t.Context(), joinTokenSettingKey, enc); err != nil {
		t.Fatal(err)
	}
	if err := check("two"); err != nil {
		t.Fatalf("no replica runs: %v", err)
	}
	now := time.Now().UTC()
	if err := st.RegisterReplica(t.Context(), store.Replica{ID: "r1", InternalAddr: "x", StartedAt: now, HeartbeatAt: now}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := check("one"); err != nil {
		t.Fatalf("the same secret: %v", err)
	}
	if err := check("two"); err == nil {
		t.Fatal("another secret than the running replica has")
	}
}

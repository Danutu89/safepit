package app

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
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
		"backwards":           {Config{RelayListen: "10.0.0.1:7445-7443", Store: pg, HA: true}, secret, "7445-7443"},
		"range from 0":        {Config{RelayListen: "10.0.0.1:0-3", Store: pg, HA: true}, secret, "from 1 to 65535"},
		"huge range":          {Config{RelayListen: "10.0.0.1:1024-65535", Store: pg, HA: true}, secret, "at most 100"},
		"one advertised port": {Config{RelayListen: ":7443-7445", RelayAdvertise: "10.0.0.1:7443", Store: pg, HA: true}, secret, "as many ports"},
		"another range":       {Config{RelayListen: ":7443-7445", RelayAdvertise: "10.0.0.1:7443-7444", Store: pg, HA: true}, secret, "as many ports"},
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

// During a handover, and with several replicas on one host, each takes a port of
// its own out of the range, and says which one it is.
func TestNetworkRelayPortRange(t *testing.T) {
	first := freePorts(t, 3)
	log := slog.New(slog.DiscardHandler)
	listen := func(cfg Config) (net.Listener, string, error) {
		cfg.Logger = log
		ln, at, err := listenNetworkRelay(t.Context(), &cfg)
		if err == nil {
			t.Cleanup(func() { ln.Close() })
		}
		return ln, at, err
	}
	ports := fmt.Sprintf("%d-%d", first, first+2)
	var held []net.Listener
	for i := range 3 {
		ln, at, err := listen(Config{RelayListen: "127.0.0.1:" + ports, RelayAdvertise: "relay.example.com:17443-17445"})
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("127.0.0.1:%d", first+i); ln.Addr().String() != want {
			t.Errorf("listens on %s, want %s", ln.Addr(), want)
		}
		if want := fmt.Sprintf("relay.example.com:%d", 17443+i); at != want {
			t.Errorf("says %s, want %s", at, want)
		}
		held = append(held, ln)
	}
	if _, _, err := listen(Config{RelayListen: "127.0.0.1:" + ports}); err == nil || !strings.Contains(err.Error(), "every port") {
		t.Errorf("with every port taken: %v", err)
	}
	held[1].Close()
	if _, at, err := listen(Config{RelayListen: "127.0.0.1:" + ports}); err != nil || at != fmt.Sprintf("127.0.0.1:%d", first+1) {
		t.Errorf("the port of one that ended: %q %v", at, err)
	}
	// A single one says what to do about it.
	if _, _, err := listen(Config{RelayListen: fmt.Sprintf("127.0.0.1:%d", first)}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("127.0.0.1:%d-%d", first, first+2)) {
		t.Errorf("one port that is taken: %v", err)
	}
}

// freePorts returns the first of n ports in a row that nobody listens on.
func freePorts(t *testing.T, n int) int {
	t.Helper()
	for range 50 {
		_, p, _ := net.SplitHostPort(freePort(t))
		first, _ := strconv.Atoi(p)
		free := 0
		for ; free < n; free++ {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", first+free))
			if err != nil {
				break
			}
			ln.Close()
		}
		if free == n {
			return first
		}
	}
	t.Fatalf("no %d free ports in a row", n)
	return 0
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

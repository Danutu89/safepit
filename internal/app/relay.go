package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

// checkRelay refuses a relay between hosts that cannot work, before anything
// starts. The cluster secret must be there already: one made up now would be
// known to this replica only.
func checkRelay(cfg *Config) error {
	if cfg.RelayListen == "" {
		if cfg.RelayAdvertise != "" {
			return errors.New("--relay-advertise needs --relay-listen, the address to listen on for the other replicas")
		}
		return nil
	}
	if !cfg.HA {
		return errors.New("--relay-listen needs --ha: only the replicas of one gateway relay to each other")
	}
	if !isPostgres(cfg.Store) {
		return errors.New("--relay-listen is for replicas on several hosts, which can only share Postgres: use --store=postgres://…, or leave it out for replicas on one host")
	}
	host, _, err := net.SplitHostPort(cfg.RelayListen)
	if err != nil {
		return fmt.Errorf("--relay-listen %q: must be host:port", cfg.RelayListen)
	}
	if cfg.RelayAdvertise != "" {
		if err := cluster.CheckRelayHostPort(cfg.RelayAdvertise); err != nil {
			return fmt.Errorf("--relay-advertise %q: %w", cfg.RelayAdvertise, err)
		}
	} else if ip, err := netip.ParseAddr(host); host == "" || err == nil && ip.Unmap().IsUnspecified() {
		return fmt.Errorf("--relay-listen %q listens on every address: say with --relay-advertise=host:port which one the other replicas dial", cfg.RelayListen)
	}
	secret, err := ReadClusterSecret(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("--relay-listen: every replica needs the same cluster secret, in SAFEPIT_CLUSTER_SECRET or in %s, and there is none here", filepath.Join(cfg.DataDir, "cluster-secret"))
	}
	if len(secret) < cluster.MinRelaySecret {
		return fmt.Errorf("--relay-listen: the cluster secret must have at least %d bytes, and random ones: whoever reaches the relay could guess a weak one", cluster.MinRelaySecret)
	}
	if cfg.PreviewSecret == "" && os.Getenv("SAFEPIT_PREVIEW_SECRET") == "" {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "preview-secret")); err != nil {
			cfg.Logger.Warn("no preview secret here yet, so this replica makes its own: links with a token work on every replica only with the same SAFEPIT_PREVIEW_SECRET")
		}
	}
	return nil
}

func isPostgres(dsn string) bool {
	return dsn == "postgres" || strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

// listenNetworkRelay listens for the replicas on other hosts and returns the
// address they dial.
func listenNetworkRelay(ctx context.Context, cfg *Config) (net.Listener, string, error) {
	lc := net.ListenConfig{KeepAliveConfig: gateway.RelayKeepAlive}
	ln, err := lc.Listen(ctx, "tcp", cfg.RelayListen)
	if err != nil {
		return nil, "", fmt.Errorf("--relay-listen: %w", err)
	}
	advertise := cfg.RelayAdvertise
	if advertise == "" {
		host, _, _ := net.SplitHostPort(cfg.RelayListen)
		_, port, _ := net.SplitHostPort(ln.Addr().String()) // the real one, for port 0
		advertise = net.JoinHostPort(host, port)
		if err := cluster.CheckRelayHostPort(advertise); err != nil {
			ln.Close()
			return nil, "", fmt.Errorf("--relay-listen %q: %w; or set --relay-advertise", cfg.RelayListen, err)
		}
	}
	host, _, _ := net.SplitHostPort(advertise)
	if ip, err := netip.ParseAddr(host); host == "localhost" || err == nil && ip.Unmap().IsLoopback() {
		cfg.Logger.Warn("the relay address is a loopback one: replicas on other hosts can't reach it", "addr", advertise)
	}
	return ln, advertise, nil
}

// checkSharedSecret refuses to join running replicas that have another cluster
// secret: no relay would work, and this start would replace the join token they
// share with one that they can't read.
func checkSharedSecret(ctx context.Context, replicas store.ReplicaStore, settings store.SettingsStore, secret string) error {
	enc, err := settings.GetSetting(ctx, joinTokenSettingKey)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := cluster.Decrypt(secret, enc); err == nil {
		return nil
	}
	live, err := replicas.ListReplicas(ctx, time.Now().UTC().Add(-gateway.ReplicaTTL))
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return errors.New("--relay-listen: the replicas that run on this database have another cluster secret; give every replica the same SAFEPIT_CLUSTER_SECRET")
	}
	return nil
}

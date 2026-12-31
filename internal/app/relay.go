package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	listen, err := relayAddrs(cfg.RelayListen)
	if err != nil {
		return fmt.Errorf("--relay-listen %q: %w", cfg.RelayListen, err)
	}
	host, _, _ := net.SplitHostPort(listen[0])
	if cfg.RelayAdvertise != "" {
		advertise, err := relayAddrs(cfg.RelayAdvertise)
		if err == nil {
			err = cluster.CheckRelayHostPort(advertise[0])
		}
		if err != nil {
			return fmt.Errorf("--relay-advertise %q: %w", cfg.RelayAdvertise, err)
		}
		if len(advertise) != len(listen) {
			return fmt.Errorf("--relay-advertise %q: needs as many ports as --relay-listen %q: the first stands for the first, and so on", cfg.RelayAdvertise, cfg.RelayListen)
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

// maxRelayPorts bounds a range of ports: each replica that starts tries them in
// turn.
const maxRelayPorts = 100

// relayAddrs is each address of host:port or host:first-last.
func relayAddrs(spec string) ([]string, error) {
	host, port, err := net.SplitHostPort(spec)
	if err != nil {
		return nil, errors.New("must be host:port, or host:first-last")
	}
	from, to, isRange := strings.Cut(port, "-")
	if !isRange {
		return []string{spec}, nil
	}
	first, err1 := strconv.ParseUint(from, 10, 16)
	last, err2 := strconv.ParseUint(to, 10, 16)
	switch {
	case err1 != nil || err2 != nil || first == 0 || first > last:
		return nil, fmt.Errorf("ports %s: must be two numbers from 1 to 65535, the lower one first", port)
	case last-first >= maxRelayPorts:
		return nil, fmt.Errorf("ports %s: at most %d", port, maxRelayPorts)
	}
	var addrs []string
	for p := first; p <= last; p++ {
		addrs = append(addrs, net.JoinHostPort(host, strconv.FormatUint(p, 10)))
	}
	return addrs, nil
}

func isPostgres(dsn string) bool {
	return dsn == "postgres" || strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

// listenNetworkRelay listens for the replicas on other hosts and returns the
// address they dial. Of a range it takes the first port that is free: while a
// process hands over, and until the old one has nothing open any more, both are
// replicas, each with its own certificate.
func listenNetworkRelay(ctx context.Context, cfg *Config) (net.Listener, string, error) {
	addrs, err := relayAddrs(cfg.RelayListen)
	if err != nil {
		return nil, "", fmt.Errorf("--relay-listen %q: %w", cfg.RelayListen, err)
	}
	lc := net.ListenConfig{KeepAliveConfig: gateway.RelayKeepAlive}
	var ln net.Listener
	nth := 0
	for nth = range addrs {
		if ln, err = lc.Listen(ctx, "tcp", addrs[nth]); !errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	switch {
	case errors.Is(err, syscall.EADDRINUSE) && len(addrs) > 1:
		return nil, "", fmt.Errorf("--relay-listen: every port of %s is taken: each replica on this host has one, and so has each process that handed over and still has something open (sp server status shows them)", cfg.RelayListen)
	case errors.Is(err, syscall.EADDRINUSE):
		return nil, "", fmt.Errorf("--relay-listen: %w: a server that hands over keeps its port until it ends, so give a range%s", err, exampleRange(cfg.RelayListen))
	case err != nil:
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
	} else {
		theirs, err := relayAddrs(advertise)
		if err != nil || nth >= len(theirs) {
			ln.Close()
			return nil, "", fmt.Errorf("--relay-advertise %q: not the ports of --relay-listen %q", advertise, cfg.RelayListen)
		}
		advertise = theirs[nth]
	}
	host, _, _ := net.SplitHostPort(advertise)
	if ip, err := netip.ParseAddr(host); host == "localhost" || err == nil && ip.Unmap().IsLoopback() {
		cfg.Logger.Warn("the relay address is a loopback one: replicas on other hosts can't reach it", "addr", advertise)
	}
	return ln, advertise, nil
}

// exampleRange is ", such as host:7443-7445", with room for the two processes
// that may still have something open when the next one comes.
func exampleRange(spec string) string {
	host, port, _ := net.SplitHostPort(spec)
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n+maxOlder > 65535 {
		return ""
	}
	return fmt.Sprintf(", such as %s", net.JoinHostPort(host, fmt.Sprintf("%d-%d", n, n+maxOlder)))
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

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/version"
)

// checkMetricsListen refuses an address that others than this machine and a
// private network may reach: who asks for metrics needs no key.
func checkMetricsListen(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return fmt.Errorf("--metrics-listen %q: want an IP address and a port, like 127.0.0.1:9464", addr)
	}
	ip := ap.Addr().Unmap()
	if ip.IsUnspecified() || !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !cgnat.Contains(ip) {
		return fmt.Errorf("--metrics-listen %q: metrics need no key, so they are only for an address of a private network, or 127.0.0.1", addr)
	}
	return nil
}

// openMetrics opens the port of the metrics, which is the one of the process
// before this one when that has it. serveMetrics has it answer.
//
// It never has SO_REUSEPORT: with several gateways on it, each answer would be
// of another one, and the counters would jump.
func (a *App) openMetrics(cfg *Config) error {
	if cfg.MetricsListen == "" {
		if cfg.BackupStamp != "" {
			return errors.New("--backup-stamp is only for the metrics: set --metrics-listen too")
		}
		return nil
	}
	if err := checkMetricsListen(cfg.MetricsListen); err != nil {
		return err
	}
	alone := *cfg
	alone.ReusePort = false
	ln, err := a.listen(&alone, "metrics", cfg.MetricsListen)
	if err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	a.newMetrics(cfg)
	a.lnMetrics, a.MetricsURL = ln, "http://"+ln.Addr().String()+"/metrics"
	return nil
}

// newMetrics makes the registry of the process: for the port of Prometheus, for
// OTLP, or both.
func (a *App) newMetrics(cfg *Config) {
	r := metrics.New()
	cfg.metrics, a.cfg.metrics = r, r
	metrics.AddProcess(r, version.Version, a.since)
	metrics.AddBackup(r, cfg.BackupStamp)
	r.OnScrape(a.askCounted)
}

// serveMetrics is the end of Start: what the metrics show is there.
func (a *App) serveMetrics() {
	if a.cfg.metrics == nil {
		return
	}
	a.countOpen(a.cfg.metrics)
	if a.lnMetrics == nil {
		return // sent over OTLP only
	}
	a.srvMetrics = &http.Server{Handler: a.cfg.metrics.Handler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second}
	// A connection that Prometheus keeps would go on asking the old process after
	// a handover.
	a.srvMetrics.SetKeepAlivesEnabled(false)
	go a.srvMetrics.Serve(a.lnMetrics)
}

// countOpen has r show what is open, here and in the processes before this one.
func (a *App) countOpen(r *metrics.Registry) {
	open := metrics.OpenConnections(r)
	replaced := r.Gauge("safepit_replaced_processes", "Processes that handed over and still have something open.")
	r.OnScrape(func(context.Context) {
		olders, count := a.olders(), a.open()
		for _, o := range olders {
			for kind, n := range o.Open {
				count[kind] += n
			}
		}
		open.SetAll(count)
		replaced.Set(float64(len(olders)))
	})
}

// observeStore counts what the store does.
func observeStore(r *metrics.Registry, st store.Store) {
	db, ok := st.(*store.SQL)
	if r == nil || !ok {
		return
	}
	m := metrics.NewDB(r)
	db.Observe(m.Took)
	pools := db.Pools()
	for name, p := range pools {
		m.Pool(name, func() float64 { return float64(p.Stats().WaitCount) }, func() float64 { return p.Stats().WaitDuration.Seconds() })
	}
	r.OnScrape(func(context.Context) {
		for name, p := range pools {
			st := p.Stats()
			m.Connections.Set(float64(st.InUse), name, "used")
			m.Connections.Set(float64(st.Idle), name, "idle")
			m.MaxConnections.Set(float64(st.MaxOpenConnections), name)
		}
	})
}

// observeSnapshots counts the requests to S3, if the snapshots are there.
func observeSnapshots(r *metrics.Registry, st snapshot.SnapshotStore) {
	s3, ok := st.(interface {
		WrapTransport(func(http.RoundTripper) http.RoundTripper)
	})
	if !ok {
		return
	}
	if r != nil {
		s3.WrapTransport(metrics.NewObjects(r).Transport)
	}
	if telemetry.Current() != nil {
		// Each try by itself, as the metrics count them.
		s3.WrapTransport(func(rt http.RoundTripper) http.RoundTripper {
			return telemetry.RoundTripper(rt, "s3", "safepit.s3", s3Spans)
		})
	}
}

// s3Spans is how many requests to S3 under one span have a span of their own.
const s3Spans = 16

// ---- The processes before this one ----

// countedLimit is how long the process before this one may take to say what it
// counted, with what it asks the one before itself.
const countedLimit = time.Second

// askCounted has the counters go on from those of the process before this one,
// which still counts what is open there. One that doesn't answer, or is of a
// version without metrics, changes nothing: what it said last stays.
func (a *App) askCounted(ctx context.Context) {
	o := a.older.Load()
	if o == nil || a.cfg.metrics == nil {
		return
	}
	var s metrics.Snapshot
	if err := o.peer.Ask(ctx, msgMetrics, nil, &s, countedLimit); err == nil {
		a.cfg.metrics.SetOlder(s)
	}
}

// olderCounted takes the last that the process before this one says, at its end.
func (a *App) olderCounted(m *handover.Message) error {
	var s metrics.Snapshot
	if err := m.Into(&s); err != nil {
		return err
	}
	a.cfg.metrics.SetOlder(s)
	return nil
}

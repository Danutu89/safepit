package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/version"
)

// telemetryFlush bounds what a process that stops waits for its last spans,
// metrics and logs: a collector that is down must not hold up a stop.
const telemetryFlush = 5 * time.Second

// startTelemetry has the process send what cfg.Telemetry says (docs/METRICS.md,
// "OpenTelemetry"). The metrics that are sent are those of the port of
// Prometheus, which get a registry of their own when there is no port.
func (a *App) startTelemetry(cfg *Config) error {
	t := cfg.Telemetry
	if !t.Enabled() && cfg.metrics == nil {
		return nil
	}
	if t.Enabled() && !t.NoMetrics && cfg.metrics == nil {
		a.newMetrics(cfg)
	}
	opts := telemetry.Options{Role: cfg.Role, Version: version.Version, Region: cfg.Region, Metrics: cfg.metrics, Warn: a.warnOnly}
	if cfg.Role != "gateway" {
		opts.NodeID = cfg.NodeID
	}
	p, err := telemetry.New(t, opts)
	if err != nil || p == nil {
		return err
	}
	if m := metrics.NewTelemetry(cfg.metrics); m != nil {
		p.ObserveSpans(m.Step)
		if p.Sends() {
			m.Items(func(signal, result string) float64 {
				c := p.Stats()[signal]
				return float64(map[string]uint64{"sent": c.Sent, "failed": c.Failed, "dropped": c.Dropped}[result])
			})
		}
	}
	p.Start()
	a.telemetry = p
	if p.Sends() {
		a.log.Info("telemetry: sending over OTLP", "service", serviceOf(p))
	}
	return nil
}

func serviceOf(p *telemetry.Provider) string {
	for _, a := range p.Resource() {
		if a.Key == "service.name" {
			return a.AsString()
		}
	}
	return ""
}

// knownTelemetry adds to what is sent what the process knows once it runs.
func (a *App) knownTelemetry() {
	if a.telemetry == nil {
		return
	}
	if a.Gateway != nil {
		a.telemetry.SetResource(telemetry.String("safepit.region", a.Gateway.Region()))
	}
	if a.Node != nil {
		a.telemetry.SetResource(telemetry.String("safepit.node.id", a.Node.ID()), telemetry.String("safepit.runtime", a.Node.Runtime()))
	}
}

// stopTelemetry sends what is left, for a little while.
func (a *App) stopTelemetry() {
	if a.telemetry == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetryFlush)
	defer cancel()
	a.telemetry.Shutdown(ctx)
}

// warnOnly tells of a failure of telemetry in the journal only: sent over OTLP,
// it would be one more record for a collector that doesn't take them.
func (a *App) warnOnly(msg string, args ...any) {
	h := a.log.Handler()
	if t, ok := h.(*telemetry.Handler); ok {
		h = t.Inner()
	}
	slog.New(h).Warn(msg, args...)
}

// Package telemetry sends traces, metrics and logs over OTLP/HTTP, to an
// OpenTelemetry collector or a service such as Tracely (docs/METRICS.md).
//
// It has no dependency: the wire format is written here (otlp.go) and tested
// against the types of opentelemetry-proto. Without an endpoint there is no
// Provider, and then every Span is nil and costs a load of a pointer.
package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	goruntime "runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
)

// current is the Provider of the process, nil when there is none.
var current atomic.Pointer[Provider]

// Current is the Provider that spans go to, nil when there is none.
func Current() *Provider { return current.Load() }

// Options are what the process says of itself.
type Options struct {
	Role    string // all, gateway or node: the default service.name
	Version string
	NodeID  string
	Region  string
	// Metrics is what is sent as metrics: the same registry as the port of
	// Prometheus. Nil sends none.
	Metrics *metrics.Registry
	// Warn is where the failures of telemetry itself are told, at most once a
	// minute each: never through the logs that are sent.
	Warn func(msg string, args ...any)
}

// Provider sends what one process records.
type Provider struct {
	cfg     Config
	sampler sampler
	exp     *exporter
	started time.Time
	warn    func(string, ...any)

	resource atomic.Pointer[[]Attr]
	spans    *batcher[*Span]     // nil: traces are not sent
	logs     *batcher[logRecord] // nil: logs are not sent
	metrics  *metrics.Registry   // nil: metrics are not sent

	observer atomic.Pointer[func(name, result string, d time.Duration)]

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	warned   sync.Map // what -> time.Time

	// Counted for safepit_telemetry_*.
	sent, failed [3]atomic.Uint64
}

// Signals, for the counters.
const (
	sigTraces = iota
	sigMetrics
	sigLogs
)

var signalNames = [3]string{"traces", "metrics", "logs"}

// New makes the Provider of cfg, or returns nil when cfg sends nothing. Start
// has it work.
//
// With nothing to send but opts.Metrics, it is a Provider that only counts the
// durations of spans (ObserveSpans), for the port of Prometheus.
func New(cfg Config, opts Options) (*Provider, error) {
	if !cfg.Enabled() {
		if opts.Metrics == nil {
			return nil, nil
		}
		return &Provider{sampler: sampler{name: "always_off"}, started: time.Now(), stop: make(chan struct{}), warn: func(string, ...any) {}}, nil
	}
	if err := cfg.check(); err != nil {
		return nil, err
	}
	s, err := newSampler(cfg.Sampler, cfg.SamplerArg)
	if err != nil {
		return nil, err
	}
	exp, err := newExporter(&cfg)
	if err != nil {
		return nil, err
	}
	p := &Provider{cfg: cfg, sampler: s, exp: exp, started: time.Now(), warn: opts.Warn, stop: make(chan struct{})}
	if p.warn == nil {
		p.warn = func(msg string, args ...any) { slog.New(slog.NewTextHandler(os.Stderr, nil)).Warn(msg, args...) }
	}
	res, err := resourceOf(cfg, opts)
	if err != nil {
		return nil, err
	}
	p.resource.Store(&res)
	if cfg.tracesURL != "" {
		p.spans = newBatcher(p, sigTraces, cfg.QueueSize, cfg.BatchSize, cfg.SpanDelay, p.exportSpans)
	}
	if cfg.logsURL != "" {
		p.logs = newBatcher(p, sigLogs, cfg.QueueSize, cfg.BatchSize, cfg.LogDelay, p.exportLogs)
	}
	if cfg.metricsURL != "" {
		p.metrics = opts.Metrics
	}
	return p, nil
}

// Start has p send, and makes it the Provider of the process.
func (p *Provider) Start() {
	if p == nil {
		return
	}
	if p.spans != nil {
		p.wg.Add(1)
		go func() { defer p.wg.Done(); p.spans.run() }()
	}
	if p.logs != nil {
		p.wg.Add(1)
		go func() { defer p.wg.Done(); p.logs.run() }()
	}
	if p.metrics != nil {
		p.wg.Add(1)
		go func() { defer p.wg.Done(); p.metricLoop() }()
	}
	current.Store(p)
}

// Shutdown sends what is left, within ctx, and stops. Spans that end afterwards
// are not sent.
func (p *Provider) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	current.CompareAndSwap(p, nil)
	p.stopOnce.Do(func() { close(p.stop) })
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	// What is still there goes now, in the time left.
	var errs []error
	if p.spans != nil {
		errs = append(errs, p.spans.drain(ctx))
	}
	if p.logs != nil {
		errs = append(errs, p.logs.drain(ctx))
	}
	if p.metrics != nil {
		errs = append(errs, p.exportMetrics(ctx))
	}
	if p.exp != nil {
		p.exp.close()
	}
	return errors.Join(errs...)
}

// Flush sends all that was recorded until now (tests, and the end of sp).
func (p *Provider) Flush(ctx context.Context) error {
	if p == nil {
		return nil
	}
	var errs []error
	if p.spans != nil {
		errs = append(errs, p.spans.drain(ctx))
	}
	if p.logs != nil {
		errs = append(errs, p.logs.drain(ctx))
	}
	if p.metrics != nil {
		errs = append(errs, p.exportMetrics(ctx))
	}
	return errors.Join(errs...)
}

// SetResource adds attributes of the process that are known only once it has
// started: the id of its node, its region.
func (p *Provider) SetResource(attrs ...Attr) {
	if p == nil {
		return
	}
	for {
		old := p.resource.Load()
		var res []Attr
		if old != nil {
			res = slices.Clone(*old)
		}
		for _, a := range attrs {
			if a.v.kind == kindString && a.v.s == "" {
				continue
			}
			i := slices.IndexFunc(res, func(r Attr) bool { return r.Key == a.Key })
			if i >= 0 {
				res[i] = a.clean()
			} else {
				res = append(res, a.clean())
			}
		}
		if p.resource.CompareAndSwap(old, &res) {
			return
		}
	}
}

// Resource is what p says of the process (tests).
func (p *Provider) Resource() []Attr {
	if r := p.resource.Load(); r != nil {
		return *r
	}
	return nil
}

// Sends reports whether p sends anything, rather than only counting.
func (p *Provider) Sends() bool { return p != nil && p.exp != nil }

// ObserveSpans has f count the duration of every span that is not a server
// span, sent or not: the metric of the steps.
func (p *Provider) ObserveSpans(f func(name, result string, d time.Duration)) {
	if p != nil {
		p.observer.Store(&f)
	}
}

func (p *Provider) observe(name, result string, d time.Duration) {
	if p == nil {
		return
	}
	if f := p.observer.Load(); f != nil {
		(*f)(name, result, d)
	}
}

// Counted is how many spans, metric exports and log records were sent, failed or
// were dropped because the queue was full, by signal.
type Counted struct {
	Sent, Failed, Dropped uint64
}

// Stats is Counted for traces, metrics and logs.
func (p *Provider) Stats() map[string]Counted {
	out := map[string]Counted{}
	if p == nil {
		return out
	}
	for i, name := range signalNames {
		c := Counted{Sent: p.sent[i].Load(), Failed: p.failed[i].Load()}
		switch i {
		case sigTraces:
			if p.spans != nil {
				c.Dropped = p.spans.dropped.Load()
			}
		case sigLogs:
			if p.logs != nil {
				c.Dropped = p.logs.dropped.Load()
			}
		}
		out[name] = c
	}
	return out
}

// tell warns of a failure of telemetry, once a minute for each what.
func (p *Provider) tell(what string, err error) {
	now := time.Now()
	if last, ok := p.warned.Load(what); ok && now.Sub(last.(time.Time)) < time.Minute {
		return
	}
	p.warned.Store(what, now)
	p.warn("telemetry: "+what+" failed; Safepit goes on without it", "err", err)
}

func resourceOf(cfg Config, opts Options) ([]Attr, error) {
	name := map[string]string{"gateway": "safepit-gateway", "node": "safepit-node"}[opts.Role]
	if name == "" {
		name = "safepit-server"
	}
	host, _ := os.Hostname()
	id := make([]byte, 16)
	rand.Read(id)
	res := []Attr{
		String("service.name", name),
		String("service.namespace", "safepit"),
		String("service.version", opts.Version),
		String("service.instance.id", hex.EncodeToString(id)),
		String("host.name", host),
		String("host.arch", goruntime.GOARCH),
		String("os.type", goruntime.GOOS),
		Int("process.pid", os.Getpid()),
		String("safepit.role", first(opts.Role, "all")),
		String("telemetry.sdk.name", "safepit"),
		String("telemetry.sdk.language", "go"),
		String("telemetry.sdk.version", opts.Version),
	}
	if opts.NodeID != "" {
		res = append(res, String("safepit.node.id", opts.NodeID))
	}
	if opts.Region != "" {
		res = append(res, String("safepit.region", opts.Region))
	}
	user, err := ParseAttributes(cfg.ResourceAttributes)
	if err != nil {
		return nil, err
	}
	set := func(a Attr) {
		a = a.clean()
		if i := slices.IndexFunc(res, func(r Attr) bool { return r.Key == a.Key }); i >= 0 {
			res[i] = a
		} else {
			res = append(res, a)
		}
	}
	for _, a := range user {
		set(a)
	}
	// deployment.environment is the older name of deployment.environment.name:
	// a collector may fill in the newer one with its own default.
	has := func(k string) bool { return slices.ContainsFunc(res, func(r Attr) bool { return r.Key == k }) }
	for _, a := range user {
		if a.Key == "deployment.environment" && !has("deployment.environment.name") {
			set(String("deployment.environment.name", a.v.s))
		}
	}
	if cfg.ServiceName != "" {
		set(String("service.name", cfg.ServiceName))
	}
	for _, a := range res {
		if a.Key == "service.name" && a.v.s == "" {
			return nil, fmt.Errorf("OTEL_SERVICE_NAME: must not be empty")
		}
	}
	return res, nil
}

// ---- Batches ----

// batcher sends what is added in batches, from a queue with a bound: what comes
// while it is full is dropped and counted, so that a slow or absent collector
// never holds up a request. Adding takes a mutex and wakes nobody, except the
// one that sends when a batch is full: a request pays no switch of goroutines.
type batcher[T any] struct {
	p       *Provider
	signal  int
	queue   int
	batch   int
	delay   time.Duration
	export  func(context.Context, []T) error
	dropped atomic.Uint64
	wake    chan struct{}
	flush   chan chan struct{}

	mu  sync.Mutex // of buf
	buf []T

	sending sync.Mutex // one export at a time
}

func newBatcher[T any](p *Provider, signal, queue, batch int, delay time.Duration, export func(context.Context, []T) error) *batcher[T] {
	return &batcher[T]{p: p, signal: signal, queue: queue, batch: batch, delay: delay, export: export, wake: make(chan struct{}, 1), flush: make(chan chan struct{})}
}

func (b *batcher[T]) add(v T) {
	b.mu.Lock()
	if len(b.buf) >= b.queue {
		b.mu.Unlock()
		b.dropped.Add(1)
		return
	}
	b.buf = append(b.buf, v)
	full := len(b.buf) == b.batch
	b.mu.Unlock()
	if full {
		select {
		case b.wake <- struct{}{}:
		default:
		}
	}
}

// take is all that waits, in the order it came.
func (b *batcher[T]) take() []T {
	b.mu.Lock()
	defer b.mu.Unlock()
	items := b.buf
	b.buf = nil
	return items
}

func (b *batcher[T]) run() {
	t := time.NewTicker(b.delay)
	defer t.Stop()
	for {
		select {
		case <-b.wake:
			b.sendAll(context.Background(), b.take())
		case <-t.C:
			b.sendAll(context.Background(), b.take())
		case done := <-b.flush:
			b.sendAll(context.Background(), b.take())
			close(done)
		case <-b.p.stop:
			return
		}
	}
}

// sendAll sends items in batches, each within the timeout, or within ctx if it
// ends sooner.
func (b *batcher[T]) sendAll(ctx context.Context, items []T) error {
	b.sending.Lock()
	defer b.sending.Unlock()
	var errs []error
	for len(items) > 0 {
		n := min(len(items), b.batch)
		c, cancel := context.WithTimeout(ctx, b.p.cfg.Timeout)
		errs = append(errs, b.sendCtx(c, items[:n]))
		cancel()
		items = items[n:]
	}
	return errors.Join(errs...)
}

func (b *batcher[T]) sendCtx(ctx context.Context, items []T) error {
	err := b.export(ctx, items)
	if err != nil {
		b.p.failed[b.signal].Add(uint64(len(items)))
		b.p.tell("sending "+signalNames[b.signal], err)
		return err
	}
	b.p.sent[b.signal].Add(uint64(len(items)))
	return nil
}

// drain sends what is in the queue now: through run while it runs, else itself.
func (b *batcher[T]) drain(ctx context.Context) error {
	select {
	case <-b.p.stop:
	default:
		done := make(chan struct{})
		select {
		case b.flush <- done:
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		case <-b.p.stop:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.sendAll(ctx, b.take())
}

package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Danutu89/safepit/internal/metrics"
)

// collector is an OTLP/HTTP receiver that keeps what it gets, decoded with the
// types of opentelemetry-proto. TracesData, LogsData and MetricsData are the
// Export*ServiceRequest messages on the wire, without the packages of gRPC.
type collector struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	traces  []*tracepb.TracesData
	logs    []*logspb.LogsData
	metrics []*metricspb.MetricsData
	headers []http.Header
	raw     [][]byte
	status  int // answered; 0 = 200
}

func newCollector(t *testing.T) *collector {
	c := &collector{t: t}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("gzip: %v", err)
				return
			}
			body = z
		}
		b, _ := io.ReadAll(body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.headers = append(c.headers, r.Header.Clone())
		c.raw = append(c.raw, b)
		if c.status != 0 {
			w.WriteHeader(c.status)
			return
		}
		var m proto.Message
		switch r.URL.Path {
		case "/v1/traces":
			x := &tracepb.TracesData{}
			c.traces, m = append(c.traces, x), x
		case "/v1/logs":
			x := &logspb.LogsData{}
			c.logs, m = append(c.logs, x), x
		case "/v1/metrics":
			x := &metricspb.MetricsData{}
			c.metrics, m = append(c.metrics, x), x
		default:
			t.Errorf("path %s", r.URL.Path)
			return
		}
		if err := proto.Unmarshal(b, m); err != nil {
			t.Errorf("%s: not OTLP protobuf: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *collector) spans() []*tracepb.Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*tracepb.Span
	for _, r := range c.traces {
		for _, rs := range r.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				out = append(out, ss.Spans...)
			}
		}
	}
	return out
}

func attr(kvs []*commonpb.KeyValue, key string) *commonpb.AnyValue {
	for _, kv := range kvs {
		if kv.Key == key {
			return kv.Value
		}
	}
	return nil
}

// start makes and starts a Provider that sends to c; it stops with the test.
func start(t *testing.T, c *collector, env map[string]string, opts Options) *Provider {
	t.Helper()
	if env == nil {
		env = map[string]string{}
	}
	if _, ok := env["OTEL_EXPORTER_OTLP_ENDPOINT"]; !ok {
		env["OTEL_EXPORTER_OTLP_ENDPOINT"] = c.srv.URL
	}
	cfg, err := FromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if opts.Role == "" {
		opts.Role = "gateway"
	}
	opts.Version = "v0.0.0-test"
	opts.Warn = func(m string, a ...any) { t.Log(append([]any{m}, a...)...) }
	p, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.Shutdown(ctx)
	})
	return p
}

func flush(t *testing.T, p *Provider) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSpansReachCollector(t *testing.T) {
	c := newCollector(t)
	p := start(t, c, map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Bearer%20abc, X-Other = two",
		"OTEL_RESOURCE_ATTRIBUTES":   "deployment.environment=dev,safepit.region=eu",
	}, Options{NodeID: "node-1"})
	ctx, root := Start(context.Background(), "node.create", String("safepit.sandbox.id", "sb_1"), Int("size", 3))
	_, child := StartKind(ctx, KindClient, "firecracker.restore", Bool("ready", true), Float("f", 1.5), Strings("l", []string{"a", "b"}))
	child.Event("retry", Int("try", 2))
	child.Fail(context.DeadlineExceeded)
	child.End()
	root.End()
	root.End() // once
	flush(t, p)

	spans := c.spans()
	if len(spans) != 2 {
		t.Fatalf("spans: %d", len(spans))
	}
	ch, rt := spans[0], spans[1]
	if ch.Name != "firecracker.restore" || rt.Name != "node.create" {
		t.Fatalf("names %q %q", ch.Name, rt.Name)
	}
	if !bytes.Equal(ch.TraceId, rt.TraceId) || !bytes.Equal(ch.ParentSpanId, rt.SpanId) || len(rt.ParentSpanId) != 0 {
		t.Fatal("parent and trace ids don't match")
	}
	if ch.Kind != tracepb.Span_SPAN_KIND_CLIENT || rt.Kind != tracepb.Span_SPAN_KIND_INTERNAL {
		t.Fatalf("kinds %v %v", ch.Kind, rt.Kind)
	}
	if ch.Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR || attr(ch.Attributes, "error.type").GetStringValue() != "timeout" {
		t.Fatalf("status %v", ch.Status)
	}
	if len(ch.Events) != 2 || ch.Events[0].Name != "retry" || attr(ch.Events[0].Attributes, "try").GetIntValue() != 2 || ch.Events[1].Name != "exception" {
		t.Fatalf("events %v", ch.Events)
	}
	if attr(ch.Attributes, "ready").GetBoolValue() != true || attr(ch.Attributes, "f").GetDoubleValue() != 1.5 || len(attr(ch.Attributes, "l").GetArrayValue().GetValues()) != 2 {
		t.Fatalf("attributes %v", ch.Attributes)
	}
	if attr(rt.Attributes, "size").GetIntValue() != 3 || attr(rt.Attributes, "safepit.sandbox.id").GetStringValue() != "sb_1" {
		t.Fatalf("attributes %v", rt.Attributes)
	}
	if rt.EndTimeUnixNano < rt.StartTimeUnixNano || rt.StartTimeUnixNano == 0 || rt.Flags&1 != 1 {
		t.Fatalf("times %d %d flags %x", rt.StartTimeUnixNano, rt.EndTimeUnixNano, rt.Flags)
	}
	res := c.traces[0].ResourceSpans[0].Resource.Attributes
	for k, want := range map[string]string{
		"service.name": "safepit-gateway", "service.namespace": "safepit", "service.version": "v0.0.0-test",
		"deployment.environment": "dev", "deployment.environment.name": "dev", "safepit.region": "eu", "safepit.node.id": "node-1",
	} {
		if got := attr(res, k).GetStringValue(); got != want {
			t.Errorf("resource %s = %q, want %q", k, got, want)
		}
	}
	h := c.headers[0]
	if h.Get("Authorization") != "Bearer abc" || h.Get("X-Other") != "two" || h.Get("Content-Type") != "application/x-protobuf" || h.Get("Content-Encoding") != "gzip" {
		t.Fatalf("headers %v", h)
	}
}

func TestNoProviderNoCost(t *testing.T) {
	cfg, err := FromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, Options{})
	if p != nil || err != nil {
		t.Fatalf("New without endpoint = %v, %v", p, err)
	}
	ctx := context.Background()
	allocs := testing.AllocsPerRun(100, func() {
		c, s := Start(ctx, "x", String("a", "b"))
		s.Set(Int("n", 1))
		s.Fail(errors.New("x"))
		s.End()
		_ = c
	})
	if allocs > 1 { // the variadic slice at most
		t.Fatalf("allocations without a provider: %v", allocs)
	}
}

func TestTraceparent(t *testing.T) {
	sc, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || !sc.Sampled || sc.TraceID.String() != "4bf92f3577b34da6a3ce929d0e0e4736" || sc.SpanID.String() != "00f067aa0ba902b7" {
		t.Fatalf("%+v %v", sc, ok)
	}
	if sc.Traceparent() != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
		t.Fatal(sc.Traceparent())
	}
	for _, bad := range []string{
		"", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0", "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01", "ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra",
	} {
		if _, ok := ParseTraceparent(bad); ok {
			t.Errorf("%q was taken", bad)
		}
	}
	if _, ok := ParseTraceparent("01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-later"); !ok {
		t.Error("a later version with more fields is taken, as W3C says")
	}
}

func TestSampler(t *testing.T) {
	for _, tc := range []struct {
		name, arg string
		parent    SpanContext
		want      bool
	}{
		{"", "", SpanContext{}, true},
		{"always_off", "", SpanContext{}, false},
		{"parentbased_always_on", "", SpanContext{TraceID: TraceID{1}, SpanID: SpanID{1}, Sampled: false}, false},
		{"parentbased_always_off", "", SpanContext{TraceID: TraceID{1}, SpanID: SpanID{1}, Sampled: true}, true},
		{"traceidratio", "0", SpanContext{}, false},
		{"traceidratio", "1", SpanContext{}, true},
	} {
		s, err := newSampler(tc.name, tc.arg)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.sample(tc.parent, newTraceID()); got != tc.want {
			t.Errorf("%s(%s) = %v", tc.name, tc.arg, got)
		}
	}
	half, _ := newSampler("traceidratio", "0.5")
	n := 0
	for range 4000 {
		if half.sample(SpanContext{}, newTraceID()) {
			n++
		}
	}
	if n < 1700 || n > 2300 {
		t.Errorf("0.5 sampled %d of 4000", n)
	}
	for _, bad := range [][2]string{{"sometimes", ""}, {"traceidratio", "2"}, {"traceidratio", "x"}} {
		if _, err := newSampler(bad[0], bad[1]); err == nil {
			t.Errorf("%v taken", bad)
		}
	}
}

// A request's own context is its parent only after Adopt, and can't have it
// sampled when this process would not.
func TestServerAdopt(t *testing.T) {
	c := newCollector(t)
	p := start(t, c, map[string]string{"OTEL_TRACES_SAMPLER": "parentbased_traceidratio", "OTEL_TRACES_SAMPLER_ARG": "0"}, Options{})
	_ = p
	var adopt bool
	h := Server(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adopt {
			Adopt(r.Context())
		}
		_, s := Start(r.Context(), "work")
		s.End()
	}), ServerOptions{Header: HeaderTraceparent, StateHeader: HeaderTracestate})
	call := func(flags string) {
		req := httptest.NewRequest("GET", "/x", nil)
		req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"+flags)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	// The process samples nothing of its own: a client that says sampled changes
	// nothing, adopted or not.
	call("01")
	adopt = true
	call("01")
	flush(t, p)
	if n := len(c.spans()); n != 0 {
		t.Fatalf("%d spans sent with a ratio of 0", n)
	}
}

func TestServerAdoptContinues(t *testing.T) {
	c := newCollector(t)
	p := start(t, c, nil, Options{})
	adopt := false
	h := Server(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adopt {
			Adopt(r.Context())
		}
		_, s := Start(r.Context(), "work")
		s.End()
		w.WriteHeader(503)
	}), ServerOptions{Header: HeaderTraceparent, StateHeader: HeaderTracestate})
	call := func(flags string) {
		req := httptest.NewRequest("GET", "/x", nil)
		req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"+flags)
		req.Header.Set("Tracestate", "lv=s:1")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	call("01") // not adopted: a trace of its own
	adopt = true
	call("01") // adopted: the caller's trace
	call("00") // the caller does not sample it: neither does this process
	flush(t, p)
	spans := c.spans()
	if len(spans) != 4 {
		t.Fatalf("%d spans", len(spans))
	}
	caller := "4bf92f3577b34da6a3ce929d0e0e4736"
	if got := TraceID(spans[1].TraceId).String(); got == caller {
		t.Fatal("a request that was not adopted continued the caller's trace")
	}
	if got := TraceID(spans[3].TraceId).String(); got != caller || SpanID(spans[3].ParentSpanId).String() != "00f067aa0ba902b7" || spans[3].TraceState != "lv=s:1" {
		t.Fatalf("adopted span: trace %s parent %x state %q", got, spans[3].ParentSpanId, spans[3].TraceState)
	}
	if spans[3].Flags&0x300 != 0x300 {
		t.Fatalf("flags %x: the parent is remote", spans[3].Flags)
	}
	if spans[3].Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR || attr(spans[3].Attributes, "http.response.status_code").GetIntValue() != 503 {
		t.Fatal("503 is an error of the server span")
	}
}

func TestRoute(t *testing.T) {
	c := newCollector(t)
	p := start(t, c, nil, Options{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sandboxes/{id}/exec", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/internal/v1/sandboxes/{id}/guest/{path...}", func(http.ResponseWriter, *http.Request) {})
	h := Server(Routed(mux), ServerOptions{})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/sandboxes/sb_abc/exec", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/internal/v1/sandboxes/sb_abc/guest/v1/files?path=/etc/secret", nil))
	flush(t, p)
	spans := c.spans()
	if len(spans) != 2 || spans[0].Name != "POST /v1/sandboxes/{id}/exec" || spans[1].Name != "GET /internal/v1/sandboxes/{id}/guest/{path...}" {
		t.Fatalf("%v", spans)
	}
	for _, s := range spans {
		if attr(s.Attributes, "safepit.sandbox.id").GetStringValue() != "sb_abc" {
			t.Fatalf("%s: %v", s.Name, s.Attributes)
		}
		for _, kv := range s.Attributes {
			if strings.Contains(kv.Value.GetStringValue(), "secret") {
				t.Fatalf("the query was sent: %v", kv)
			}
		}
	}
}

func TestInjectExtract(t *testing.T) {
	c := newCollector(t)
	start(t, c, nil, Options{})
	ctx, s := Start(context.Background(), "x")
	defer s.End()
	h := http.Header{}
	h.Set("X-Trace", "forged")
	Inject(ctx, h, "X-Trace", "X-State")
	got, ok := Extract(h, "X-Trace", "X-State")
	if !ok || got.TraceID != s.SpanContext().TraceID || got.SpanID != s.SpanContext().SpanID || !got.Remote {
		t.Fatalf("%+v", got)
	}
	h2 := http.Header{"X-Trace": {"forged"}}
	Inject(context.Background(), h2, "X-Trace", "X-State")
	if h2.Get("X-Trace") != "" {
		t.Fatal("without a span the header stays")
	}
}

func TestLogs(t *testing.T) {
	c := newCollector(t)
	p := start(t, c, nil, Options{})
	var out bytes.Buffer
	log := slog.New(NewHandler(slog.NewTextHandler(&out, nil))).With("role", "node").WithGroup("sb")
	ctx, s := Start(context.Background(), "x")
	log.InfoContext(ctx, "created", "id", "sb_1", "took", 3*time.Millisecond, "err", errors.New("token=abc"))
	log.Debug("not taken")
	log.Warn("without a trace")
	s.End()
	flush(t, p)
	if !strings.Contains(out.String(), "created") {
		t.Fatal("the line was not printed")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var recs int
	for _, r := range c.logs {
		for _, rl := range r.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, lr := range sl.LogRecords {
					recs++
					switch lr.Body.GetStringValue() {
					case "created":
						if TraceID(lr.TraceId) != s.SpanContext().TraceID || SpanID(lr.SpanId) != s.SpanContext().SpanID {
							t.Error("the record is not linked to its span")
						}
						if lr.SeverityNumber != 9 || lr.SeverityText != "INFO" {
							t.Errorf("severity %v %s", lr.SeverityNumber, lr.SeverityText)
						}
						if attr(lr.Attributes, "role").GetStringValue() != "node" || attr(lr.Attributes, "sb.id").GetStringValue() != "sb_1" || attr(lr.Attributes, "sb.took").GetStringValue() != "3ms" {
							t.Errorf("attributes %v", lr.Attributes)
						}
						if attr(lr.Attributes, "sb.err").GetStringValue() != "token=[redacted]" {
							t.Errorf("err %v", attr(lr.Attributes, "sb.err"))
						}
					case "without a trace":
						if len(lr.TraceId) != 0 || lr.SeverityNumber != 13 {
							t.Errorf("warn: %v", lr)
						}
					default:
						t.Errorf("record %q", lr.Body.GetStringValue())
					}
				}
			}
		}
	}
	if recs != 2 {
		t.Fatalf("%d records", recs)
	}
}

func TestMetrics(t *testing.T) {
	c := newCollector(t)
	r := metrics.New()
	r.Counter("safepit_test_total", "Things.", metrics.Label{Name: "result", Values: []string{"ok", "error"}}).With("ok").Add(3)
	r.Gauge("safepit_test_bytes", "Bytes.").Set(42)
	r.Histogram("safepit_test_duration_seconds", "Took.", []float64{0.1, 1}, metrics.Label{Name: "op"}).With("create").Observe(300 * time.Millisecond)
	p := start(t, c, nil, Options{Metrics: r})
	flush(t, p)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.metrics) == 0 {
		t.Fatal("no metrics")
	}
	got := map[string]bool{}
	for _, rm := range c.metrics[0].ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				got[m.Name] = true
				switch m.Name {
				case "safepit_test_total":
					sum := m.GetSum()
					if sum == nil || !sum.IsMonotonic || sum.AggregationTemporality != 2 || len(sum.DataPoints) != 2 {
						t.Fatalf("sum %v", m)
					}
					for _, dp := range sum.DataPoints {
						want := 0.0
						if attr(dp.Attributes, "result").GetStringValue() == "ok" {
							want = 3
						}
						if dp.GetAsDouble() != want || dp.StartTimeUnixNano == 0 || dp.TimeUnixNano < dp.StartTimeUnixNano {
							t.Fatalf("point %v", dp)
						}
					}
				case "safepit_test_bytes":
					if g := m.GetGauge(); g == nil || g.DataPoints[0].GetAsDouble() != 42 || m.Unit != "By" {
						t.Fatalf("gauge %v", m)
					}
				case "safepit_test_duration_seconds":
					h := m.GetHistogram()
					if h == nil || m.Unit != "s" || len(h.DataPoints) != 1 {
						t.Fatalf("histogram %v", m)
					}
					dp := h.DataPoints[0]
					if dp.Count != 1 || dp.GetSum() < 0.29 || len(dp.BucketCounts) != 3 || dp.BucketCounts[1] != 1 || len(dp.ExplicitBounds) != 2 || dp.ExplicitBounds[1] != 1 || attr(dp.Attributes, "op").GetStringValue() != "create" {
						t.Fatalf("point %v", dp)
					}
				}
			}
		}
	}
	for _, n := range []string{"safepit_test_total", "safepit_test_bytes", "safepit_test_duration_seconds"} {
		if !got[n] {
			t.Errorf("%s missing", n)
		}
	}
}

// A collector that is down, slow or full never holds up what records.
func TestCollectorDown(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": srv.URL, "OTEL_BSP_MAX_QUEUE_SIZE": "8", "OTEL_BSP_MAX_EXPORT_BATCH_SIZE": "4", "OTEL_EXPORTER_OTLP_TIMEOUT": "200"}
	cfg, _ := FromEnv(func(k string) string { return env[k] })
	p, err := New(cfg, Options{Role: "node", Warn: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	p.Start()
	began := time.Now()
	for range 1000 {
		_, s := Start(context.Background(), "x")
		s.End()
	}
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Fatalf("1000 spans took %v with the collector stuck", took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	p.Shutdown(ctx)
	st := p.Stats()["traces"]
	if st.Dropped == 0 || st.Sent != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestRetry(t *testing.T) {
	c := newCollector(t)
	c.status = http.StatusServiceUnavailable
	p := start(t, c, map[string]string{"OTEL_EXPORTER_OTLP_TIMEOUT": "5000"}, Options{})
	_, s := Start(context.Background(), "x")
	s.End()
	flush(t, p)
	c.mu.Lock()
	n := len(c.raw)
	c.mu.Unlock()
	if n != 3 {
		t.Fatalf("%d tries, want 3", n)
	}
	if st := p.Stats()["traces"]; st.Failed != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestConfig(t *testing.T) {
	for _, env := range []map[string]string{
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "grpc://x"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://user:pw@x"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://x", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://x", "OTEL_EXPORTER_OTLP_HEADERS": "novalue"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://x", "OTEL_TRACES_SAMPLER": "what"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://x", "OTEL_METRIC_EXPORT_INTERVAL": "10"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://x", "OTEL_RESOURCE_ATTRIBUTES": "nokey"},
	} {
		cfg, err := FromEnv(func(k string) string { return env[k] })
		if err == nil {
			_, err = New(cfg, Options{})
		}
		if err == nil {
			t.Errorf("%v taken", env)
		} else if strings.Contains(err.Error(), "pw") {
			t.Errorf("the error names the password: %v", err)
		}
	}
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://x", "OTEL_SDK_DISABLED": "true"}
	cfg, _ := FromEnv(func(k string) string { return env[k] })
	if cfg.Enabled() {
		t.Fatal("OTEL_SDK_DISABLED")
	}
	if _, err := FromEnv(func(k string) string { return map[string]string{"OTEL_TRACES_EXPORTER": "zipkin"}[k] }); err == nil {
		t.Fatal("zipkin taken")
	}
}

func TestHeadersFile(t *testing.T) {
	c := newCollector(t)
	f := t.TempDir() + "/headers"
	if err := writeFile(f, "Authorization=Bearer tok\nX-Scope-OrgID=safepit\n"); err != nil {
		t.Fatal(err)
	}
	p := start(t, c, map[string]string{"SAFEPIT_OTEL_HEADERS_FILE": f, "OTEL_EXPORTER_OTLP_COMPRESSION": "none"}, Options{})
	_, s := Start(context.Background(), "x")
	s.End()
	flush(t, p)
	h := c.headers[0]
	if h.Get("Authorization") != "Bearer tok" || h.Get("X-Scope-Orgid") != "safepit" || h.Get("Content-Encoding") != "" {
		t.Fatalf("%v", h)
	}
}

// A method that a client makes up isn't a name of its own.
func TestMethodIsBounded(t *testing.T) {
	for in, want := range map[string]string{"GET": "GET", "CONNECT": "CONNECT", "get": "_OTHER", "X-kumquat-1": "_OTHER", "": "_OTHER"} {
		if got := Method(in); got != want {
			t.Errorf("Method(%q) = %q, want %q", in, got, want)
		}
	}
}

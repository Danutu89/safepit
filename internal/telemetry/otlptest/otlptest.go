// Package otlptest is an OTLP/HTTP receiver for tests: it keeps every body it
// gets and decodes it with the types of opentelemetry-proto.
package otlptest

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// Collector receives OTLP/HTTP on URL.
type Collector struct {
	URL string

	mu      sync.Mutex
	raw     [][]byte
	headers []http.Header
	traces  []*tracepb.TracesData
	logs    []*logspb.LogsData
	metrics []*metricspb.MetricsData
}

// New starts a Collector that stops with t.
func New(t testing.TB) *Collector {
	c := &Collector{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("otlptest: gzip: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body = z
		}
		b, err := io.ReadAll(body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.raw = append(c.raw, b)
		c.headers = append(c.headers, r.Header.Clone())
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
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := proto.Unmarshal(b, m); err != nil {
			t.Errorf("otlptest: %s is not OTLP protobuf: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(srv.Close)
	c.URL = srv.URL
	return c
}

// Raw is every body that came, decompressed.
func (c *Collector) Raw() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.raw...)
}

// Headers are those of every request.
func (c *Collector) Headers() []http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]http.Header(nil), c.headers...)
}

// Contains reports whether any body that came has s.
func (c *Collector) Contains(s string) bool {
	for _, b := range c.Raw() {
		if bytes.Contains(b, []byte(s)) {
			return true
		}
	}
	return false
}

// Span is a span with the resource it came with.
type Span struct {
	*tracepb.Span
	Resource map[string]string
}

// Spans are all that came.
func (c *Collector) Spans() []Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Span
	for _, d := range c.traces {
		for _, rs := range d.ResourceSpans {
			res := map[string]string{}
			for _, kv := range rs.GetResource().GetAttributes() {
				res[kv.Key] = kv.Value.GetStringValue()
			}
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					out = append(out, Span{s, res})
				}
			}
		}
	}
	return out
}

// Logs are all the records that came.
func (c *Collector) Logs() []*logspb.LogRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*logspb.LogRecord
	for _, d := range c.logs {
		for _, rl := range d.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				out = append(out, sl.LogRecords...)
			}
		}
	}
	return out
}

// Metrics are the names of all the metrics that came.
func (c *Collector) Metrics() map[string]*metricspb.Metric {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]*metricspb.Metric{}
	for _, d := range c.metrics {
		for _, rm := range d.ResourceMetrics {
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					out[m.Name] = m
				}
			}
		}
	}
	return out
}

// Attr is the value of key in attrs as text, "" when it isn't there.
func Attr(s *tracepb.Span, key string) string {
	for _, kv := range s.Attributes {
		if kv.Key == key {
			if v := kv.Value.GetStringValue(); v != "" {
				return v
			}
			return kv.Value.String()
		}
	}
	return ""
}

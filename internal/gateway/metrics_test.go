package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
)

func countingServer(t *testing.T) (*Server, func() string) {
	t.Helper()
	r := metrics.New()
	s, err := New(Config{Store: store.NewMemory(), Domain: "x.test", Metrics: metrics.NewGateway(r), ReaperInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.ShowMetrics(r)
	return s, func() string { return string(r.Text(context.Background())) }
}

func wantLines(t *testing.T, text string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(text, l+"\n") {
			t.Errorf("no %q in the metrics", l)
		}
	}
}

// Without metrics the handler is the one from before.
func TestNoMetricsNoWrapper(t *testing.T) {
	s, err := New(Config{Store: store.NewMemory(), ReaperInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(*countedWriter); ok {
			t.Error("the answer is counted")
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if s.routed(s.mux) != http.Handler(s.mux) {
		t.Error("the mux is wrapped")
	}
}

// A client that left is no error of the server.
func TestCountsWhoLeft(t *testing.T) {
	s, text := countingServer(t)
	for _, end := range []func(w http.ResponseWriter, r *http.Request){
		func(w http.ResponseWriter, r *http.Request) { s.writeErr(w, r, errors.New("cut")) },
		func(http.ResponseWriter, *http.Request) {},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); end(w, r) })).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/x", nil).WithContext(ctx))
	}
	wantLines(t, text(), `safepit_http_requests_total{route="other",code="gone"} 2`, `safepit_http_requests_total{route="other",code="5xx"} 0`)
}

// 5xx of an app behind a preview is not the gateway's, but its own answers are.
func TestCountsWhoFailedAPreview(t *testing.T) {
	s, text := countingServer(t)
	for _, h := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
		func(w http.ResponseWriter, r *http.Request) { s.writeErr(w, r, errStopping) },
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = "3000-abc.safepit.x.test"
		s.counted(h).ServeHTTP(httptest.NewRecorder(), r)
	}
	wantLines(t, text(), `safepit_http_requests_total{route="preview",code="app"} 1`, `safepit_http_requests_total{route="preview",code="5xx"} 1`)
}

// The time is until the answer begins, also for one that then goes on.
func TestTimesTheBeginning(t *testing.T) {
	s, text := countingServer(t)
	h := s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		if got := text(); !strings.Contains(got, `safepit_http_requests_total{route="other",code="2xx"} 1`) {
			t.Error("an answer under way is not counted yet")
		}
		time.Sleep(60 * time.Millisecond)
		io.WriteString(w, "done")
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	wantLines(t, text(), `safepit_http_request_duration_seconds_bucket{route="other",le="0.05"} 1`, `safepit_http_bytes_total{kind="other",direction="out"} 4`)
}

// What a client sends right behind its request reaches who takes the connection
// over, and all bytes are counted once.
func TestCountsAHijackedConnection(t *testing.T) {
	s, text := countingServer(t)
	srv := httptest.NewServer(s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		if n := rw.Reader.Buffered(); n != 5 {
			t.Errorf("%d bytes came early, want 5", n)
		}
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n\r\n")
		rw.Flush()
		io.CopyN(c, rw, 11)
		if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
			t.Error(err)
		}
		if _, ok := c.(interface{ NetConn() net.Conn }).NetConn().(*net.TCPConn); !ok {
			t.Error("the socket can't be found")
		}
		io.Copy(io.Discard, rw) // until the client ends its side
	})))
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /v1/sandboxes/a/pty HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\nearly")
	in := bufio.NewReader(c)
	resp, err := http.ReadResponse(in, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatal(resp, err)
	}
	io.WriteString(c, " later")
	if b, err := io.ReadAll(in); err != nil || string(b) != "early later" {
		t.Errorf("came back: %q %v", b, err)
	}
	wantLines(t, text(), `safepit_http_bytes_total{kind="terminal",direction="in"} 11`, `safepit_http_bytes_total{kind="terminal",direction="out"} 47`,
		`safepit_http_requests_total{route="other",code="1xx"} 1`)
}

func TestNodeStates(t *testing.T) {
	now := time.Now()
	for want, n := range map[string]store.Node{
		"ready":    {State: "ready", LastHeartbeat: now},
		"cordoned": {State: "ready", LastHeartbeat: now, Cordoned: true},
		"draining": {State: "draining", LastHeartbeat: now},
		"silent":   {State: "ready", LastHeartbeat: now.Add(-NodeTTL - time.Second)},
		"revoked":  {State: "revoked", LastHeartbeat: now.Add(-time.Hour)},
	} {
		if got := nodeState(n, now); got != want {
			t.Errorf("%+v is %s, want %s", n, got, want)
		}
	}
}

// BenchmarkRequest is a request without a node, with and without metrics: on
// counts the request, steps also the steps of its spans as a server with
// --metrics-listen does, and traces sends them over OTLP (to a server that takes
// them and drops them).
func BenchmarkRequest(b *testing.B) {
	for _, name := range []string{"off", "on", "steps", "traces"} {
		b.Run(name, func(b *testing.B) {
			var m *metrics.Gateway
			reg := metrics.New()
			if name != "off" {
				m = metrics.NewGateway(reg)
			}
			if name == "steps" {
				p, err := telemetry.New(telemetry.Config{}, telemetry.Options{Role: "gateway", Metrics: reg})
				if err != nil {
					b.Fatal(err)
				}
				p.ObserveSpans(metrics.NewTelemetry(reg).Step)
				p.Start()
				defer p.Shutdown(context.Background())
			}
			if name == "traces" {
				sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) }))
				defer sink.Close()
				p, err := telemetry.New(telemetry.Config{Endpoint: sink.URL, NoMetrics: true, NoLogs: true}, telemetry.Options{Role: "gateway"})
				if err != nil {
					b.Fatal(err)
				}
				p.Start()
				defer p.Shutdown(context.Background())
			}
			s, err := New(Config{Store: store.NewMemory(), Domain: "x.test", Metrics: m, ReaperInterval: -1})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			key, err := s.CreateAPIKey(b.Context(), "o", "k")
			if err != nil {
				b.Fatal(err)
			}
			h := s.Handler()
			r := httptest.NewRequest("GET", "/v1/sandboxes", nil)
			r.Header.Set("Authorization", "Bearer "+key)
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(httptest.NewRecorder(), r)
			}
		})
	}
}

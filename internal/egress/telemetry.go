package egress

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// ServeHTTP serves the sandbox's requests and tunnels, each one a span
// "egress <METHOD>" of its own trace: the host, the port, whether it was let
// through, and how many credentials were added with which header names. Never
// a value, a path or a body.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if telemetry.Current() == nil {
		p.serve(w, r)
		return
	}
	host, port := r.URL.Hostname(), r.URL.Port()
	if r.Method == http.MethodConnect {
		host, port, _ = net.SplitHostPort(r.Host)
	}
	attrs := []telemetry.Attr{telemetry.String("safepit.sandbox.id", p.SandboxID), telemetry.String("server.address", host)}
	if n, err := strconv.Atoi(port); err == nil {
		attrs = append(attrs, telemetry.Int("server.port", n))
	}
	if pol := p.Policy(); host != "" {
		attrs = append(attrs, telemetry.Bool("safepit.egress.intercept", len(credentialsFor(&pol, host)) > 0))
	}
	ctx, span := telemetry.Start(r.Context(), "egress "+telemetry.Method(r.Method), attrs...)
	sw := &decisionWriter{ResponseWriter: w}
	defer func() {
		traceDecision(span, sw)
		span.End()
	}()
	p.serve(sw, r.WithContext(ctx))
}

// tracedInner gives each request inside an intercepted tunnel a span under that
// of the tunnel.
func (p *Proxy) tracedInner(tunnel context.Context, h http.Handler) http.Handler {
	parent := telemetry.SpanFrom(tunnel)
	if parent == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, span := telemetry.Start(telemetry.ContextWith(r.Context(), parent), "egress "+telemetry.Method(r.Method), telemetry.String("safepit.sandbox.id", p.SandboxID), telemetry.String("server.address", r.Host))
		sw := &decisionWriter{ResponseWriter: w}
		defer func() {
			traceDecision(span, sw)
			span.End()
		}()
		h.ServeHTTP(sw, r.WithContext(ctx))
	})
}

func traceDecision(span *telemetry.Span, w *decisionWriter) {
	if w.Header().Get(HeaderDenied) != "" {
		span.Set(telemetry.String("safepit.egress.decision", "denied"), telemetry.String("safepit.egress.reason", w.Header().Get(HeaderReason)))
		return
	}
	span.Set(telemetry.String("safepit.egress.decision", "allowed"))
	if w.code != 0 {
		span.Set(telemetry.Int("http.response.status_code", w.code))
	}
	if w.code >= 500 {
		span.SetStatus(true, "upstream failed: "+strconv.Itoa(w.code))
	}
}

// traceInjected notes the credentials that out carries: how many, and the names
// of their headers.
func traceInjected(out *http.Request, used []proto.Credential) {
	span := telemetry.SpanFrom(out.Context())
	if !span.Recording() {
		return
	}
	names := make([]string, len(used))
	for i, c := range used {
		names[i] = c.Header
	}
	span.Set(telemetry.Int("safepit.egress.injected.count", len(used)), telemetry.Strings("safepit.egress.injected.headers", names))
}

// decisionWriter notes the status of the answer.
type decisionWriter struct {
	http.ResponseWriter
	code int
}

func (w *decisionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *decisionWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *decisionWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *decisionWriter) Flush() { http.NewResponseController(w.ResponseWriter).Flush() }

func (w *decisionWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

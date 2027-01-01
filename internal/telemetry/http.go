package telemetry

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// The headers of W3C Trace Context. Inside an installation the gateway and its
// nodes use their own (proto.HeaderTrace): the standard ones of a request go on
// to the program in the sandbox as they came, for its own tracing.
const (
	HeaderTraceparent = "Traceparent"
	HeaderTracestate  = "Tracestate"
)

// Extract reads a span context from the header name, and the tracestate from
// stateName ("" = none).
func Extract(h http.Header, name, stateName string) (SpanContext, bool) {
	sc, ok := ParseTraceparent(h.Get(name))
	if !ok {
		return sc, false
	}
	if stateName != "" {
		if st := strings.TrimSpace(h.Get(stateName)); len(st) <= maxTraceState {
			sc.State = st
		}
	}
	return sc, true
}

// Inject puts the span of ctx in h, under name and stateName. Without a span it
// takes out what is there: a client must not choose the parent.
func Inject(ctx context.Context, h http.Header, name, stateName string) {
	sc := SpanFrom(ctx).SpanContext()
	if !sc.IsValid() {
		h.Del(name)
		if stateName != "" {
			h.Del(stateName)
		}
		return
	}
	h.Set(name, sc.Traceparent())
	if stateName != "" {
		if sc.State != "" {
			h.Set(stateName, sc.State)
		} else {
			h.Del(stateName)
		}
	}
}

// ServerOptions are those of Server.
type ServerOptions struct {
	// Header and StateHeader carry the context of the caller.
	Header, StateHeader string
	// Skip is for requests that get no span: health checks, long polls.
	Skip func(*http.Request) bool
	// Untraced is for requests whose headers are not the caller's to give, such as
	// previews, whose trace context is that of the program in the sandbox: they
	// begin a trace of their own.
	Untraced func(*http.Request) bool
	// Attrs are added at the start.
	Attrs func(*http.Request) []Attr
}

// Server gives each request to h a server span. The context that the request
// came with is its parent only once Adopt says the caller is known (an API key,
// the token of a node): until then the span begins a trace of its own.
func Server(h http.Handler, o ServerOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := current.Load()
		if p == nil || o.Skip != nil && o.Skip(r) {
			h.ServeHTTP(w, r)
			return
		}
		ctx := ctxWithoutSpan(r.Context())
		if o.Untraced == nil || !o.Untraced(r) {
			if sc, ok := Extract(r.Header, o.Header, o.StateHeader); ok {
				ctx = context.WithValue(ctx, remoteKey{}, sc)
			}
		}
		attrs := []Attr{String("http.request.method", Method(r.Method)), String("network.protocol.version", protoVersion(r))}
		if ua := r.UserAgent(); ua != "" {
			attrs = append(attrs, String("user_agent.original", ua))
		}
		if o.Attrs != nil {
			attrs = append(attrs, o.Attrs(r)...)
		}
		ctx, span := StartKind(ctx, KindServer, Method(r.Method), attrs...)
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			code := sw.code
			if code == 0 {
				code = http.StatusOK
				if ctx.Err() != nil {
					code = 499 // the client left
				}
			}
			span.Set(Int("http.response.status_code", code))
			if code >= 500 {
				span.SetStatus(true, strconv.Itoa(code)+" "+http.StatusText(code))
			}
			span.End()
		}()
		h.ServeHTTP(sw, r.WithContext(ctx))
	})
}

func protoVersion(r *http.Request) string {
	if r.ProtoMajor == 2 {
		return "2"
	}
	return "1.1"
}

// Adopt has the server span of ctx continue the trace that its request came
// with, now that the caller is known (Span.Adopt).
func Adopt(ctx context.Context) { SpanFrom(ctx).Adopt(ctx) }

// Route names the server span of r after the pattern that routes it, and notes
// the id of the sandbox or of another thing that it names.
func Route(r *http.Request, pattern string) {
	s := SpanFrom(r.Context())
	if s == nil || pattern == "" {
		return
	}
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		method, path = Method(r.Method), pattern
	}
	s.SetName(method + " " + path)
	s.Set(String("http.route", path))
	s.Set(IDsOf(path, r.URL.Path)...)
}

// IDsOf takes the ids out of a path that pattern routed: that of a sandbox as
// safepit.sandbox.id, of an exec as safepit.exec.id, of anything else as
// safepit.object.id. The rest of a path ({path...}) is not taken.
func IDsOf(pattern, path string) []Attr {
	ps := strings.Split(strings.Trim(pattern, "/"), "/")
	xs := strings.Split(strings.Trim(path, "/"), "/")
	var out []Attr
	for i, seg := range ps {
		if i >= len(xs) || !strings.HasPrefix(seg, "{") || strings.HasSuffix(seg, "...}") {
			continue
		}
		name := strings.Trim(seg, "{}")
		before := ""
		if i > 0 {
			before = ps[i-1]
		}
		switch {
		case name == "id" && (before == "sandboxes" || before == "mcp"):
			out = append(out, String("safepit.sandbox.id", xs[i]))
		case name == "id" && before == "nodes":
			out = append(out, String("safepit.node.id", xs[i]))
		case name == "id":
			out = append(out, String("safepit.object.id", xs[i]))
		case name == "exec":
			out = append(out, String("safepit.exec.id", xs[i]))
		case name == "port":
			if n, err := strconv.Atoi(xs[i]); err == nil {
				out = append(out, Int("safepit.port", n))
			}
		case name == "agent":
			out = append(out, String("safepit.agent", xs[i]))
		}
	}
	return out
}

// Routed has the spans of requests to mux named after their patterns.
func Routed(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if SpanFrom(r.Context()).keeps() {
			if _, pattern := mux.Handler(r); pattern != "" {
				Route(r, pattern)
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// statusWriter notes the status of the answer.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) FlushError() error {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Flush() { _ = w.FlushError() }

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.code == 0 {
		w.code = http.StatusSwitchingProtocols
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// ---- Clients ----

// StartRequest begins a client span for req, named name, and gives its context
// to the one that answers under header and stateHeader. The caller ends it with
// EndRequest.
func StartRequest(req *http.Request, name, header, stateHeader string, attrs ...Attr) (*http.Request, *Span) {
	ctx, span := StartKind(req.Context(), KindClient, name, attrs...)
	if span == nil {
		return req, nil
	}
	span.Set(String("http.request.method", Method(req.Method)))
	r := req.WithContext(ctx)
	if header != "" {
		r.Header = req.Header.Clone()
		Inject(ctx, r.Header, header, stateHeader)
	}
	return r, span
}

// EndRequest ends span with what came back: the status, or the error.
func EndRequest(span *Span, resp *http.Response, err error) {
	if span == nil {
		return
	}
	switch {
	case err != nil:
		span.Fail(err)
	case resp != nil:
		span.Set(Int("http.response.status_code", resp.StatusCode))
		if resp.StatusCode >= 500 {
			span.SetStatus(true, strconv.Itoa(resp.StatusCode)+" "+http.StatusText(resp.StatusCode))
		}
	}
	span.End()
}

// RoundTripper gives the requests of rt a client span named name and method, at
// most limit under one parent, and counts all of them on the parent as
// <prefix>.requests, <prefix>.errors, <prefix>.bytes_out and <prefix>.bytes_in
// (of the headers that say so). It sends no trace context: for services outside
// the installation, such as S3.
func RoundTripper(rt http.RoundTripper, name, prefix string, limit int) http.RoundTripper {
	return roundTripper{rt, name, prefix, limit}
}

type roundTripper struct {
	rt           http.RoundTripper
	name, prefix string
	limit        int
}

func (t roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	parent := SpanFrom(req.Context())
	if current.Load() == nil || parent == nil {
		return t.rt.RoundTrip(req)
	}
	var span *Span
	if parent.Take(t.name, t.limit) {
		req, span = StartRequest(req, t.name+" "+Method(req.Method), "", "")
	}
	resp, err := t.rt.RoundTrip(req)
	parent.Count(t.prefix+".requests", 1)
	if req.ContentLength > 0 {
		parent.Count(t.prefix+".bytes_out", req.ContentLength)
		span.Set(Int64("http.request.body.size", req.ContentLength))
	}
	if err == nil && resp.ContentLength > 0 {
		parent.Count(t.prefix+".bytes_in", resp.ContentLength)
		span.Set(Int64("http.response.body.size", resp.ContentLength))
	}
	if err != nil || resp.StatusCode >= 500 {
		parent.Count(t.prefix+".errors", 1)
	}
	EndRequest(span, resp, err)
	return resp, err
}

// Method is m if it is one of HTTP's, else _OTHER, as OpenTelemetry has it:
// names of spans and labels of metrics are not for what a client makes up.
func Method(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return m
	}
	return "_OTHER"
}

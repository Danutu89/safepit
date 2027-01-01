package node

import (
	"context"
	"net/http"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// op times one operation of the node: the metric safepit_node_operation_duration_seconds
// and a span node.<name> under the request that asked for it.
func (n *Node) op(ctx context.Context, name string, attrs ...telemetry.Attr) (context.Context, func(*error)) {
	done := n.cfg.Metrics.Time(name)
	ctx, span := telemetry.Start(ctx, "node."+name, append(attrs, telemetry.String("safepit.runtime", n.cfg.Runtime.Name()))...)
	return ctx, func(err *error) {
		done(err)
		span.EndErr(err)
	}
}

// step is a span of a step of an operation, ended with its error.
func step(ctx context.Context, name string, attrs ...telemetry.Attr) (context.Context, func(*error)) {
	ctx, span := telemetry.Start(ctx, name, attrs...)
	return ctx, span.EndErr
}

func sandboxAttr(id string) telemetry.Attr { return telemetry.String("safepit.sandbox.id", id) }

// traced gives each request of a gateway a server span. Its context comes in
// proto.HeaderTrace, and is its parent once the node token is checked (auth).
// What a gateway asks all the time gets none.
func (n *Node) traced(h http.Handler) http.Handler {
	return telemetry.Server(h, telemetry.ServerOptions{
		Header:      proto.HeaderTrace,
		StateHeader: proto.HeaderTraceState,
		Skip: func(r *http.Request) bool {
			if r.Method != http.MethodGet {
				return false
			}
			switch r.URL.Path {
			case "/internal/v1/info", "/internal/v1/sandboxes", "/internal/v1/held", "/internal/v1/spaces":
				return true
			}
			return false
		},
		Attrs: func(*http.Request) []telemetry.Attr {
			return []telemetry.Attr{telemetry.String("safepit.node.id", n.cfg.ID), telemetry.String("safepit.runtime", n.cfg.Runtime.Name())}
		},
	})
}

// guestRoute is the path of a call to the guest without its variable part.
func guestRoute(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) > 2 && parts[1] == "procs" {
		parts[2] = "{pid}"
	}
	return "/" + strings.Join(parts[:min(len(parts), 4)], "/")
}

// tracedGuest gives each call of the node to a guest a client span.
type tracedGuest struct{ http.RoundTripper }

func (t tracedGuest) RoundTrip(r *http.Request) (*http.Response, error) {
	r, span := telemetry.StartRequest(r, "guest "+telemetry.Method(r.Method)+" "+guestRoute(r.URL.Path), "", "")
	resp, err := t.RoundTripper.RoundTrip(r)
	telemetry.EndRequest(span, resp, err)
	return resp, err
}

// traceExec notes on the span of the request what the command did: never the
// command, its input or its output, which may hold secrets.
func (r *recorder) traceExec(span *telemetry.Span) {
	if r == nil || !span.Recording() {
		return
	}
	r.span = span
	span.Set(telemetry.String("safepit.exec.id", r.run.rec.ID), telemetry.Bool("safepit.exec.background", r.run.rec.Background))
}

// tracedEnd is called by finish, under h.mu.
func (r *recorder) tracedEnd() {
	if r.span == nil {
		return
	}
	rec := r.run.rec
	attrs := []telemetry.Attr{telemetry.String("safepit.exec.state", rec.State), telemetry.Int64("safepit.exec.duration_ms", rec.DurationMs)}
	if rec.ExitCode != nil {
		attrs = append(attrs, telemetry.Int("process.exit.code", *rec.ExitCode))
	}
	if rec.OOMKilled {
		attrs = append(attrs, telemetry.Bool("safepit.exec.oom_killed", true))
	}
	r.span.Set(attrs...)
}

// credentialCount is how many credentials the proxy injects for a sandbox: the
// number only.
func credentialCount(p *proto.EgressPolicy) int {
	if p == nil {
		return 0
	}
	return len(p.Credentials)
}

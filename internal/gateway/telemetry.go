package gateway

import (
	"context"
	"net/http"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// traced gives every request a server span (docs/METRICS.md, "Traces"). The
// W3C context that a client sends is continued once identify knows who it is;
// that of a preview is the program's in the sandbox, and stays its own.
func (s *Server) traced(h http.Handler) http.Handler {
	return telemetry.Server(h, telemetry.ServerOptions{
		Header:      telemetry.HeaderTraceparent,
		StateHeader: telemetry.HeaderTracestate,
		Skip: func(r *http.Request) bool {
			if _, _, preview := s.parsePreviewHost(r.Host); preview {
				return false
			}
			p := r.URL.Path
			return p == "/healthz" || p == "/readyz" ||
				strings.HasPrefix(p, "/internal/v1/nodes/") && (strings.HasSuffix(p, "/heartbeat") || strings.HasSuffix(p, "/tunnel"))
		},
		Untraced: func(r *http.Request) bool {
			_, _, preview := s.parsePreviewHost(r.Host)
			return preview || strings.HasPrefix(r.URL.Path, "/internal/")
		},
		Attrs: func(r *http.Request) []telemetry.Attr {
			if s.cfg.Region != "" {
				return []telemetry.Attr{telemetry.String("safepit.region", s.cfg.Region)}
			}
			return nil
		},
	})
}

// identify has the span of the request say who it is for, with ids only, and
// continue the trace of the client: it is known now.
func identify(ctx context.Context, c caller) {
	span := telemetry.SpanFrom(ctx)
	if span == nil {
		return
	}
	telemetry.Adopt(ctx)
	attrs := make([]telemetry.Attr, 0, 6)
	add := func(k, v string) {
		if v != "" {
			attrs = append(attrs, telemetry.String(k, v))
		}
	}
	add("safepit.owner.id", c.owner)
	add("safepit.key.id", c.keyID)
	if c.tokenID != c.keyID {
		add("safepit.token.id", c.tokenID)
	}
	add("safepit.admin.token.id", c.admin)
	add("safepit.actor.id", c.actor)
	if c.client != nil {
		add("safepit.client", c.client.Name)
		add("safepit.client.version", c.client.Version)
	}
	span.Set(attrs...)
}

// nodeRoute is the path of a call to a node without what changes from one call
// to the next: ids, the path in the guest after its first two segments, and
// whatever a preview asks its program.
func nodeRoute(path string) string {
	rest, ok := strings.CutPrefix(path, "/internal/v1/sandboxes/")
	if !ok {
		return path
	}
	id, tail, _ := strings.Cut(rest, "/")
	if id == "restore" && tail == "" {
		return path
	}
	route := "/internal/v1/sandboxes/{id}"
	if tail == "" {
		return route
	}
	parts := strings.Split(tail, "/")
	switch parts[0] {
	case "preview":
		return route + "/preview/{port}/{path...}"
	case "guest":
		// /guest/v1/exec, /guest/v1/files/list, /guest/v1/procs/{pid}/kill
		if len(parts) > 3 && parts[2] == "procs" {
			parts[3] = "{pid}"
		}
		return route + "/" + strings.Join(parts[:min(len(parts), 5)], "/")
	case "history":
		if len(parts) > 1 {
			parts[1] = "{exec}"
		}
	case "leases", "auth":
		if len(parts) > 1 {
			parts[1] = "{" + strings.TrimSuffix(parts[0], "s") + "}"
		}
	}
	return route + "/" + strings.Join(parts, "/")
}

// traceNode begins the client span of a call to a node, and gives the node its
// context in proto.HeaderTrace.
func traceNode(req *http.Request, nodeID string) (*http.Request, *telemetry.Span) {
	if telemetry.Current() == nil {
		// Not a client's to give: a node that traces would take it.
		req.Header.Del(proto.HeaderTrace)
		req.Header.Del(proto.HeaderTraceState)
		return req, nil
	}
	route := nodeRoute(req.URL.Path)
	attrs := []telemetry.Attr{telemetry.String("safepit.node.id", nodeID), telemetry.String("http.route", route)}
	attrs = append(attrs, telemetry.IDsOf("/internal/v1/sandboxes/{id}", req.URL.Path)...)
	return telemetry.StartRequest(req, "node "+telemetry.Method(req.Method)+" "+route, proto.HeaderTrace, proto.HeaderTraceState, attrs...)
}

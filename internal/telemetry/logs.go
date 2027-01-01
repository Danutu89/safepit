package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// maxBody bounds the text of a log record (Tracely keeps 32 KiB).
const maxBody = 8 << 10

// Handler is a slog.Handler that writes through inner as before and, when the
// Provider of the process sends logs, sends each record that inner takes, with
// the trace and span of its context: log with the *Context methods.
type Handler struct {
	inner  slog.Handler
	attrs  []Attr
	groups string
}

// NewHandler wraps inner.
func NewHandler(inner slog.Handler) *Handler { return &Handler{inner: inner} }

// Inner is the handler that writes the lines: for what must not be sent.
func (h *Handler) Inner() slog.Handler { return h.inner }

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	err := h.inner.Handle(ctx, r)
	p := current.Load()
	if p == nil || p.logs == nil {
		return err
	}
	rec := logRecord{at: r.Time, level: int(r.Level), body: cut(Scrub(r.Message), maxBody)}
	if rec.at.IsZero() {
		rec.at = time.Now()
	}
	rec.attrs = make([]Attr, 0, len(h.attrs)+r.NumAttrs())
	rec.attrs = append(rec.attrs, h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs = appendSlog(rec.attrs, h.groups, a)
		return len(rec.attrs) < maxAttrs
	})
	if s := SpanFrom(ctx); s != nil && s.sc.IsValid() {
		rec.traceID, rec.spanID, rec.sampled = s.sc.TraceID, s.sc.SpanID, s.sc.Sampled
	}
	p.logs.add(rec)
	return err
}

func (h *Handler) WithAttrs(as []slog.Attr) slog.Handler {
	c := &Handler{inner: h.inner.WithAttrs(as), groups: h.groups, attrs: append([]Attr(nil), h.attrs...)}
	for _, a := range as {
		c.attrs = appendSlog(c.attrs, h.groups, a)
	}
	return c
}

func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &Handler{inner: h.inner.WithGroup(name), attrs: h.attrs, groups: h.groups + name + "."}
}

// appendSlog adds a, flattened under its groups, as a clean Attr.
func appendSlog(out []Attr, prefix string, a slog.Attr) []Attr {
	v := a.Value.Resolve()
	key := prefix + a.Key
	switch v.Kind() {
	case slog.KindGroup:
		if a.Key != "" {
			prefix = key + "."
		}
		for _, g := range v.Group() {
			out = appendSlog(out, prefix, g)
		}
		return out
	case slog.KindString:
		return append(out, String(key, v.String()).clean())
	case slog.KindInt64:
		return append(out, Int64(key, v.Int64()).clean())
	case slog.KindUint64:
		return append(out, Int64(key, int64(min(v.Uint64(), 1<<63-1))).clean())
	case slog.KindFloat64:
		return append(out, Float(key, v.Float64()).clean())
	case slog.KindBool:
		return append(out, Bool(key, v.Bool()).clean())
	case slog.KindDuration:
		return append(out, String(key, v.Duration().String()).clean())
	case slog.KindTime:
		return append(out, String(key, v.Time().UTC().Format(time.RFC3339Nano)).clean())
	}
	var s string
	switch x := v.Any().(type) {
	case error:
		s = x.Error()
	case fmt.Stringer:
		s = x.String()
	case []string:
		return append(out, Strings(key, x).clean())
	default:
		s = fmt.Sprint(x)
	}
	return append(out, String(key, strings.TrimSpace(s)).clean())
}

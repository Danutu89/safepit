package telemetry

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/version"
)

// The wire format of OTLP, opentelemetry-proto v1: only what Safepit sends.
// otlp_test.go reads it back with the generated types of the proto.

// pb is a protobuf message being written.
type pb struct{ b []byte }

const (
	wireVarint = 0
	wire64     = 1
	wireLen    = 2
	wire32     = 5
)

func (p *pb) varint(v uint64) {
	for v >= 0x80 {
		p.b = append(p.b, byte(v)|0x80)
		v >>= 7
	}
	p.b = append(p.b, byte(v))
}

func (p *pb) tag(field, wire int) { p.varint(uint64(field)<<3 | uint64(wire)) }

// str writes a string, also an empty one (for a oneof).
func (p *pb) str(field int, s string) {
	p.tag(field, wireLen)
	p.varint(uint64(len(s)))
	p.b = append(p.b, s...)
}

// optStr writes s unless it is empty, as proto3 does.
func (p *pb) optStr(field int, s string) {
	if s != "" {
		p.str(field, s)
	}
}

func (p *pb) bytes(field int, b []byte) {
	p.tag(field, wireLen)
	p.varint(uint64(len(b)))
	p.b = append(p.b, b...)
}

func (p *pb) uint(field int, v uint64) {
	if v != 0 {
		p.tag(field, wireVarint)
		p.varint(v)
	}
}

func (p *pb) fixed64(field int, v uint64) {
	if v != 0 {
		p.rawFixed64(field, v)
	}
}

func (p *pb) rawFixed64(field int, v uint64) {
	p.tag(field, wire64)
	for i := range 8 {
		p.b = append(p.b, byte(v>>(8*i)))
	}
}

func (p *pb) fixed32(field int, v uint32) {
	if v != 0 {
		p.tag(field, wire32)
		p.b = append(p.b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
	}
}

func (p *pb) double(field int, f float64) { p.rawFixed64(field, math.Float64bits(f)) }

func (p *pb) msg(field int, write func(*pb)) {
	var c pb
	write(&c)
	p.bytes(field, c.b)
}

func nanos(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}

// ---- common/v1 and resource/v1 ----

func anyValue(p *pb, v value) {
	switch v.kind {
	case kindString:
		p.str(1, cut(Scrub(v.s), maxValue))
	case kindBool:
		p.tag(2, wireVarint)
		p.varint(uint64(v.n))
	case kindInt:
		p.tag(3, wireVarint)
		p.varint(uint64(v.n))
	case kindFloat:
		p.double(4, v.f)
	case kindStrings:
		p.msg(5, func(a *pb) { // ArrayValue
			for _, s := range v.ss {
				a.msg(1, func(e *pb) { e.str(1, cut(Scrub(s), 256)) })
			}
		})
	}
}

func keyValues(p *pb, field int, attrs []Attr) {
	for _, a := range attrs {
		p.msg(field, func(kv *pb) {
			kv.str(1, a.Key)
			kv.msg(2, func(v *pb) { anyValue(v, a.v) })
		})
	}
}

func (p *Provider) writeResource(w *pb) {
	w.msg(1, func(r *pb) { keyValues(r, 1, p.Resource()) })
}

func writeScope(w *pb) {
	w.msg(1, func(s *pb) {
		s.str(1, "github.com/Danutu89/safepit")
		s.optStr(2, version.Version)
	})
}

// ---- trace/v1 ----

func (p *Provider) exportSpans(ctx context.Context, spans []*Span) error {
	var req pb
	req.msg(1, func(rs *pb) { // ResourceSpans
		p.writeResource(rs)
		rs.msg(2, func(ss *pb) { // ScopeSpans
			writeScope(ss)
			for _, s := range spans {
				ss.msg(2, s.write)
			}
		})
	})
	return p.exp.post(ctx, sigTraces, req.b)
}

func (s *Span) write(w *pb) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.bytes(1, s.sc.TraceID[:])
	w.bytes(2, s.sc.SpanID[:])
	w.optStr(3, s.sc.State)
	if s.parent.IsValid() {
		w.bytes(4, s.parent[:])
	}
	w.str(5, s.name)
	w.uint(6, uint64(s.kind))
	w.fixed64(7, nanos(s.start))
	w.fixed64(8, nanos(s.end))
	keyValues(w, 9, s.attrs)
	w.uint(10, uint64(s.dropped))
	for _, e := range s.events {
		w.msg(11, func(ev *pb) {
			ev.fixed64(1, nanos(e.at))
			ev.str(2, e.name)
			keyValues(ev, 3, e.attrs)
		})
	}
	if s.status != statusUnset {
		w.msg(15, func(st *pb) {
			st.optStr(2, s.message)
			st.uint(3, uint64(s.status))
		})
	}
	// SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE_MASK, and IS_REMOTE for a remote parent.
	flags := uint32(0x100)
	if s.remote {
		flags |= 0x200
	}
	if s.sc.Sampled {
		flags |= 1
	}
	w.fixed32(16, flags)
}

// ---- logs/v1 ----

type logRecord struct {
	at      time.Time
	level   int // slog's
	body    string
	attrs   []Attr
	traceID TraceID
	spanID  SpanID
	sampled bool
}

// severity maps a level of slog onto SeverityNumber: DEBUG 5, INFO 9, WARN 13,
// ERROR 17, and those in between.
func severity(level int) uint64 { return uint64(min(max(9+level, 1), 24)) }

func severityText(level int) string {
	switch {
	case level < 0:
		return "DEBUG"
	case level < 4:
		return "INFO"
	case level < 8:
		return "WARN"
	}
	return "ERROR"
}

func (p *Provider) exportLogs(ctx context.Context, recs []logRecord) error {
	var req pb
	req.msg(1, func(rl *pb) { // ResourceLogs
		p.writeResource(rl)
		rl.msg(2, func(sl *pb) { // ScopeLogs
			writeScope(sl)
			for _, r := range recs {
				sl.msg(2, func(w *pb) {
					w.fixed64(1, nanos(r.at))
					w.uint(2, severity(r.level))
					w.str(3, severityText(r.level))
					w.msg(5, func(b *pb) { b.str(1, cut(Scrub(r.body), maxBody)) })
					keyValues(w, 6, r.attrs)
					if r.sampled {
						w.fixed32(8, 1)
					}
					if r.traceID.IsValid() {
						w.bytes(9, r.traceID[:])
						w.bytes(10, r.spanID[:])
					}
					w.fixed64(11, nanos(r.at))
				})
			}
		})
	})
	return p.exp.post(ctx, sigLogs, req.b)
}

// ---- metrics/v1 ----

func (p *Provider) metricLoop() {
	t := time.NewTicker(p.cfg.MetricInterval)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), p.cfg.Timeout)
			p.exportMetrics(ctx)
			cancel()
		}
	}
}

func (p *Provider) exportMetrics(ctx context.Context) error {
	fams := p.metrics.Collect(ctx)
	now := nanos(time.Now())
	start := nanos(p.started)
	var req pb
	req.msg(1, func(rm *pb) { // ResourceMetrics
		p.writeResource(rm)
		rm.msg(2, func(sm *pb) { // ScopeMetrics
			writeScope(sm)
			for _, f := range fams {
				if len(f.Series) == 0 {
					continue
				}
				sm.msg(2, func(m *pb) { writeMetric(m, f, start, now) })
			}
		})
	})
	err := p.exp.post(ctx, sigMetrics, req.b)
	if err != nil {
		p.failed[sigMetrics].Add(1)
		p.tell("sending metrics", err)
		return err
	}
	p.sent[sigMetrics].Add(1)
	return nil
}

func unitOf(name string) string {
	switch {
	case strings.HasSuffix(name, "_seconds"), strings.HasSuffix(name, "_seconds_total"):
		return "s"
	case strings.HasSuffix(name, "_bytes"), strings.HasSuffix(name, "_bytes_total"), strings.HasSuffix(name, "_bytes_per_second"):
		if strings.HasSuffix(name, "_per_second") {
			return "By/s"
		}
		return "By"
	}
	return ""
}

func labelsOf(f metrics.Family, s metrics.Series) []Attr {
	attrs := make([]Attr, 0, len(f.Labels))
	for i, l := range f.Labels {
		attrs = append(attrs, String(l, s.Labels[i]))
	}
	return attrs
}

func writeMetric(m *pb, f metrics.Family, start, now uint64) {
	m.str(1, f.Name)
	m.optStr(2, f.Help)
	m.optStr(3, unitOf(f.Name))
	number := func(field int, cumulative bool) {
		m.msg(field, func(d *pb) { // Gauge or Sum
			for _, s := range f.Series {
				d.msg(1, func(dp *pb) { // NumberDataPoint
					if cumulative {
						dp.fixed64(2, start)
					}
					dp.fixed64(3, now)
					dp.double(4, s.Value)
					keyValues(dp, 7, labelsOf(f, s))
				})
			}
			if cumulative {
				d.uint(2, 2) // AGGREGATION_TEMPORALITY_CUMULATIVE
				d.uint(3, 1) // is_monotonic
			}
		})
	}
	switch f.Kind {
	case metrics.KindGauge:
		number(5, false)
	case metrics.KindCounter:
		number(7, true)
	case metrics.KindHistogram:
		m.msg(9, func(h *pb) {
			for _, s := range f.Series {
				h.msg(1, func(dp *pb) { // HistogramDataPoint
					var count uint64
					for _, n := range s.Buckets {
						count += n
					}
					dp.fixed64(2, start)
					dp.fixed64(3, now)
					dp.fixed64(4, count)
					dp.double(5, s.Value)
					dp.msg(6, func(b *pb) {
						for _, n := range s.Buckets {
							b.b = append(b.b, byte(n), byte(n>>8), byte(n>>16), byte(n>>24), byte(n>>32), byte(n>>40), byte(n>>48), byte(n>>56))
						}
					})
					dp.msg(7, func(b *pb) {
						for _, x := range f.Bounds {
							v := math.Float64bits(x)
							b.b = append(b.b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24), byte(v>>32), byte(v>>40), byte(v>>48), byte(v>>56))
						}
					})
					keyValues(dp, 9, labelsOf(f, s))
				})
			}
			h.uint(2, 2) // cumulative
		})
	}
}

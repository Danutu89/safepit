package telemetry

import (
	"context"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

// TraceID and SpanID are those of W3C Trace Context.
type (
	TraceID [16]byte
	SpanID  [8]byte
)

func (t TraceID) String() string { return hex.EncodeToString(t[:]) }
func (s SpanID) String() string  { return hex.EncodeToString(s[:]) }

// IsValid reports whether t is not all zeros.
func (t TraceID) IsValid() bool { return t != TraceID{} }

// IsValid reports whether s is not all zeros.
func (s SpanID) IsValid() bool { return s != SpanID{} }

func newTraceID() (t TraceID) {
	for t == (TraceID{}) {
		a, b := rand.Uint64(), rand.Uint64()
		for i := range 8 {
			t[i], t[8+i] = byte(a>>(8*i)), byte(b>>(8*i))
		}
	}
	return t
}

func newSpanID() (s SpanID) {
	for s == (SpanID{}) {
		a := rand.Uint64()
		for i := range 8 {
			s[i] = byte(a >> (8 * i))
		}
	}
	return s
}

// SpanContext is what goes from one span to its children, also in another
// process.
type SpanContext struct {
	TraceID TraceID
	SpanID  SpanID
	Sampled bool
	State   string // tracestate, passed on as it came
	Remote  bool
}

// IsValid reports whether sc has ids.
func (sc SpanContext) IsValid() bool { return sc.TraceID.IsValid() && sc.SpanID.IsValid() }

// SpanKind is that of OTLP.
type SpanKind uint8

const (
	KindInternal SpanKind = 1
	KindServer   SpanKind = 2
	KindClient   SpanKind = 3
)

type statusCode uint8

const (
	statusUnset statusCode = 0
	statusOK    statusCode = 1
	statusError statusCode = 2
)

type event struct {
	at    time.Time
	name  string
	attrs []Attr
}

// Span is one timed step. A nil *Span does nothing, and that is what a process
// without telemetry has: every method can be called on it.
type Span struct {
	p         *Provider
	sc        SpanContext
	parent    SpanID
	remote    bool // parent is of another process
	kind      SpanKind
	start     time.Time
	recording bool // sampled, with somewhere to send it

	mu       sync.Mutex
	name     string
	attrs    []Attr
	dropped  int
	events   []event
	status   statusCode
	message  string
	end      time.Time
	ended    bool
	children bool
	result   string         // for the metric: ok or error
	taken    map[string]int // by Take
}

type spanKey struct{}

// remoteKey holds the context that came with a request whose sender isn't
// trusted yet: Adopt makes it the parent once the sender is known.
type remoteKey struct{}

// SpanFrom is the span that ctx carries, nil when none.
func SpanFrom(ctx context.Context) *Span {
	s, _ := ctx.Value(spanKey{}).(*Span)
	return s
}

// ContextWith is ctx with s as the span of what happens under it.
func ContextWith(ctx context.Context, s *Span) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, spanKey{}, s)
}

// withRemote is ctx with the context of a caller as the parent of the next span.
func withRemote(ctx context.Context, sc SpanContext) context.Context {
	return context.WithValue(ctx, spanKey{}, &Span{sc: sc})
}

// Start begins a span under the one of ctx. End ends it.
func Start(ctx context.Context, name string, attrs ...Attr) (context.Context, *Span) {
	return StartKind(ctx, KindInternal, name, attrs...)
}

// StartKind is Start with a kind.
func StartKind(ctx context.Context, kind SpanKind, name string, attrs ...Attr) (context.Context, *Span) {
	p := current.Load()
	if p == nil {
		return ctx, nil
	}
	s := p.newSpan(SpanFrom(ctx), kind, name, attrs)
	return context.WithValue(ctx, spanKey{}, s), s
}

// Detached is Start for something that goes on after the request that began it:
// a new trace, which links to nothing but has the attributes.
func Detached(ctx context.Context, name string, attrs ...Attr) (context.Context, *Span) {
	return Start(context.WithoutCancel(ctxWithoutSpan(ctx)), name, attrs...)
}

func ctxWithoutSpan(ctx context.Context) context.Context {
	if SpanFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, spanKey{}, (*Span)(nil))
}

func (p *Provider) newSpan(parent *Span, kind SpanKind, name string, attrs []Attr) *Span {
	s := &Span{p: p, kind: kind, name: name, start: time.Now()}
	if parent != nil && parent.sc.IsValid() {
		s.sc.TraceID, s.sc.State, s.parent, s.remote = parent.sc.TraceID, parent.sc.State, parent.sc.SpanID, parent.sc.Remote
		s.sc.Sampled = p.sampler.sample(parent.sc, s.sc.TraceID)
		parent.mu.Lock()
		parent.children = true
		parent.mu.Unlock()
	} else {
		s.sc.TraceID = newTraceID()
		s.sc.Sampled = p.sampler.sample(SpanContext{}, s.sc.TraceID)
	}
	s.sc.SpanID = newSpanID()
	s.recording = s.sc.Sampled && p.spans != nil
	if s.keeps() {
		s.attrs = make([]Attr, 0, len(attrs)+4)
		s.addLocked(attrs)
	}
	return s
}

// SpanContext is what the children of s inherit; the zero value for nil.
func (s *Span) SpanContext() SpanContext {
	if s == nil {
		return SpanContext{}
	}
	return s.sc
}

// Recording reports whether what is set on s is sent.
func (s *Span) Recording() bool { return s != nil && s.recording }

// keeps reports whether s holds what is set on it: when it is sent, and for a
// server span, which Adopt may have sent yet.
func (s *Span) keeps() bool {
	return s != nil && (s.recording || s.kind == KindServer && s.p.spans != nil)
}

// Set adds attributes.
func (s *Span) Set(attrs ...Attr) {
	if !s.keeps() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.addLocked(attrs)
	}
}

func (s *Span) addLocked(attrs []Attr) {
	for _, a := range attrs {
		if a.Key == "" || a.v.kind == 0 {
			continue
		}
		replaced := false
		for i := range s.attrs {
			if s.attrs[i].Key == a.Key {
				s.attrs[i], replaced = a.clean(), true
				break
			}
		}
		if replaced {
			continue
		}
		if len(s.attrs) >= maxAttrs {
			s.dropped++
			continue
		}
		s.attrs = append(s.attrs, a.clean())
	}
}

// SetName renames s, for a server span whose route is known once it is routed.
func (s *Span) SetName(name string) {
	if s == nil || name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.name = name
	}
}

// maxEvents is how many events a span keeps.
const maxEvents = 32

// Event notes that something happened during s.
func (s *Span) Event(name string, attrs ...Attr) {
	if !s.keeps() {
		return
	}
	clean := make([]Attr, 0, len(attrs))
	for _, a := range attrs {
		clean = append(clean, a.clean())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended && len(s.events) < maxEvents {
		s.events = append(s.events, event{at: time.Now(), name: name, attrs: clean})
	}
}

// Fail marks s as failed with err, whose message is cleaned (scrub.go). A
// context that ended is a cancellation, not a failure of s.
func (s *Span) Fail(err error) {
	if s == nil || err == nil {
		return
	}
	reason := Reason(err)
	s.mu.Lock()
	s.result = "error"
	s.mu.Unlock()
	if !s.keeps() {
		return
	}
	msg := cut(Scrub(err.Error()), 512)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.status, s.message = statusError, msg
	s.addLocked([]Attr{String("error.type", reason)})
	if len(s.events) < maxEvents {
		s.events = append(s.events, event{at: time.Now(), name: "exception", attrs: []Attr{String("exception.message", msg), String("exception.type", reason)}})
	}
}

// Reason is a short, fixed name of what err is, for error.type.
func Reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var r interface{ ErrorReason() string }
	if errors.As(err, &r) {
		if v := r.ErrorReason(); v != "" {
			return v
		}
	}
	return "error"
}

// SetStatus marks s as failed with a message that is known to be fit to send, or
// as ok when msg is "".
func (s *Span) SetStatus(failed bool, msg string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if failed {
		s.result, s.status, s.message = "error", statusError, cut(Scrub(msg), 512)
	} else if s.status == statusUnset {
		s.status = statusOK
	}
}

// End ends s. It is sent, and its duration counted, once.
func (s *Span) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended, s.end = true, time.Now()
	name, result := s.name, s.result
	s.mu.Unlock()
	if result == "" {
		result = "ok"
	}
	if s.kind != KindServer {
		s.p.observe(name, result, s.end.Sub(s.start))
	}
	if s.recording {
		s.p.spans.add(s)
	}
}

// EndErr is End, after Fail with *err: for defer span.EndErr(&err).
func (s *Span) EndErr(err *error) {
	if s == nil {
		return
	}
	if err != nil && *err != nil {
		s.Fail(*err)
	}
	s.End()
}

// Adopt has s, a server span that began a new trace, continue that of the
// context its request came with, now that the caller is known: an API key. It
// does nothing once s has children, or without such a context.
//
// The caller can sample less than this process, never more: a request that says
// it is sampled is so only when this process's own sampler would sample its
// trace too.
func (s *Span) Adopt(ctx context.Context) {
	remote, _ := ctx.Value(remoteKey{}).(SpanContext)
	if s == nil || !remote.IsValid() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.children || s.ended || s.parent.IsValid() {
		return
	}
	s.sc.TraceID, s.parent, s.sc.State, s.remote = remote.TraceID, remote.SpanID, remote.State, true
	s.sc.Sampled = remote.Sampled && s.p.sampler.sample(SpanContext{}, remote.TraceID)
	s.recording = s.sc.Sampled && s.p.spans != nil
}

// ---- W3C Trace Context ----

// Traceparent is sc as the value of a traceparent header.
func (sc SpanContext) Traceparent() string {
	flags := "00"
	if sc.Sampled {
		flags = "01"
	}
	return "00-" + sc.TraceID.String() + "-" + sc.SpanID.String() + "-" + flags
}

// ParseTraceparent reads a traceparent header; ok is false for anything else.
func ParseTraceparent(v string) (sc SpanContext, ok bool) {
	v = strings.TrimSpace(v)
	if len(v) < 55 || v[2] != '-' || v[35] != '-' || v[52] != '-' {
		return sc, false
	}
	ver, err := hex.DecodeString(v[:2])
	if err != nil || ver[0] == 0xff || ver[0] == 0 && len(v) != 55 || len(v) > 55 && v[55] != '-' {
		return sc, false
	}
	if !isLowerHex(v[3:35]) || !isLowerHex(v[36:52]) || !isLowerHex(v[53:55]) {
		return sc, false
	}
	hex.Decode(sc.TraceID[:], []byte(v[3:35]))
	hex.Decode(sc.SpanID[:], []byte(v[36:52]))
	flags, _ := hex.DecodeString(v[53:55])
	sc.Sampled, sc.Remote = flags[0]&1 == 1, true
	return sc, sc.IsValid()
}

func isLowerHex(s string) bool {
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxTraceState bounds a tracestate that is passed on (W3C: 512).
const maxTraceState = 512

// Count adds n to the integer attribute key of s: totals of what happened under
// it, such as the requests to S3 of a restore.
func (s *Span) Count(key string, n int64) {
	if !s.keeps() || n == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	for i := range s.attrs {
		if s.attrs[i].Key == key && s.attrs[i].v.kind == kindInt {
			s.attrs[i].v.n += n
			return
		}
	}
	s.addLocked([]Attr{Int64(key, n)})
}

// Take reports whether s may have one more child of kind, of at most limit: a
// restore that reads thousands of blocks has the first spans of them, and their
// totals (Count).
func (s *Span) Take(kind string, limit int) bool {
	if !s.keeps() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken == nil {
		s.taken = map[string]int{}
	}
	if s.taken[kind] >= limit {
		return false
	}
	s.taken[kind]++
	return true
}

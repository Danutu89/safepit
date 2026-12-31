// Package metrics counts what a gateway and a node do and have, and shows it in
// the text format of Prometheus (docs/METRICS.md).
//
// A label has the values that the code gives it here, and any other one is shown
// as "other". So neither the id of a sandbox, an owner or a key nor a host from
// the traffic can get into one, and the number of series is bounded.
//
// Everything works on nil too, and then does nothing: a process without
// --metrics-listen has no Registry.
package metrics

import (
	"bytes"
	"cmp"
	"context"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Other is the value of a label for whatever has none of its own.
const Other = "other"

// maxOpenValues bounds a label whose values are only known as they come: the
// routes, which the code has too.
const maxOpenValues = 300

// Label is a name with the values it may have. Without Values it takes the first
// maxOpenValues that come: only for what the code names, never for what a client
// or a sandbox says.
type Label struct {
	Name   string
	Values []string
}

// Registry is all that one process counts.
type Registry struct {
	scraping sync.Mutex // one at a time: before changes gauges
	before   []func(context.Context)

	mu       sync.Mutex
	families []*family
	byName   map[string]*family
}

// New returns an empty registry.
func New() *Registry { return &Registry{byName: map[string]*family{}} }

type kind string

const (
	counter   kind = "counter"
	gauge     kind = "gauge"
	histogram kind = "histogram"
)

type family struct {
	name, help string
	kind       kind
	labels     []Label
	bounds     []float64
	own        bool // what it counts isn't this process's: see MachineCounter

	mu     sync.RWMutex
	series map[string]*series
	seen   map[string]bool // values of the label without Values
}

// series is one line of a family, or the lines of one histogram.
type series struct {
	labels []string
	read   func() float64 // in place of n

	n     atomic.Uint64 // a counter: the count; a gauge: the bits of its value
	known atomic.Bool   // a gauge has a value

	counts []atomic.Uint64 // of a histogram, by bucket; the last is above all bounds
	sum    atomic.Int64    // in ns

	// What the processes before this one counted. Under family.mu.
	older older
}

type older struct {
	value   float64
	buckets []uint64
}

func (r *Registry) add(name, help string, k kind, labels ...Label) *family {
	f := &family{name: name, help: help, kind: k, labels: labels, series: map[string]*series{}, seen: map[string]bool{}}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byName[name] != nil {
		panic("metrics: " + name + " is there twice")
	}
	r.byName[name] = f
	r.families = append(r.families, f)
	return f
}

// all makes the series of every combination, so that a counter is there with 0
// before it counts: Prometheus sees no increase in one that begins at 1.
func (f *family) all() {
	var fill func(values []string)
	fill = func(values []string) {
		if len(values) == len(f.labels) {
			f.with(values)
			return
		}
		for _, v := range f.labels[len(values)].Values {
			fill(append(slices.Clone(values), v))
		}
	}
	fill(nil)
}

// with returns the series with these values of the labels.
func (f *family) with(values []string) *series {
	key := strings.Join(values, "\xff")
	f.mu.RLock()
	s := f.series[key]
	f.mu.RUnlock()
	if s != nil {
		return s
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.make(values)
}

// make is with for a series that may not be there yet. Caller holds f.mu.
func (f *family) make(values []string) *series {
	if len(values) != len(f.labels) {
		panic("metrics: " + f.name + " has other labels")
	}
	values = slices.Clone(values)
	for i, l := range f.labels {
		switch v := values[i]; {
		case l.Values != nil:
			if !slices.Contains(l.Values, v) {
				values[i] = Other
			}
		case !f.seen[v]:
			if len(f.seen) >= maxOpenValues {
				values[i] = Other
			} else {
				f.seen[v] = true
			}
		}
	}
	key := strings.Join(values, "\xff")
	s := f.series[key]
	if s == nil {
		s = &series{labels: values}
		if f.kind == histogram {
			s.counts = make([]atomic.Uint64, len(f.bounds)+1)
		}
		f.series[key] = s
	}
	return s
}

// ---- Counters ----

// Counter only grows.
type Counter struct{ s *series }

// Add counts n more.
func (c *Counter) Add(n uint64) {
	if c != nil {
		c.s.n.Add(n)
	}
}

// Inc counts one more.
func (c *Counter) Inc() { c.Add(1) }

// Counters are those of one name, by their labels.
type Counters struct{ f *family }

// Counter makes a family of counters.
func (r *Registry) Counter(name, help string, labels ...Label) *Counters {
	if r == nil {
		return nil
	}
	f := r.add(name, help, counter, labels...)
	f.all()
	return &Counters{f}
}

// With is the counter with these values of the labels. Who counts often keeps it.
func (c *Counters) With(values ...string) *Counter {
	if c == nil {
		return nil
	}
	return &Counter{c.f.with(values)}
}

// CounterFunc is a counter that something else keeps, as long as this process
// lives.
func (r *Registry) CounterFunc(name, help string, read func() float64) {
	if r != nil {
		r.add(name, help, counter).with(nil).read = read
	}
}

// Read has another counter be read from elsewhere, as CounterFunc.
func (c *Counters) Read(read func() float64, values ...string) {
	if c != nil {
		s := c.f.with(values)
		c.f.mu.Lock()
		defer c.f.mu.Unlock()
		s.read = read
	}
}

// MachineCounter is a family of counters that the machine keeps, not this
// process: the next one reads the same, so it takes nothing over.
func (r *Registry) MachineCounter(name, help string, labels ...Label) *Gauges {
	if r == nil {
		return nil
	}
	f := r.add(name, help, counter, labels...)
	f.own = true
	return &Gauges{f}
}

// ---- Gauges ----

// Gauges are values that go up and down, of one name, by their labels. One that
// was never set, or was forgotten, is not shown.
type Gauges struct{ f *family }

// Gauge makes a family of gauges.
func (r *Registry) Gauge(name, help string, labels ...Label) *Gauges {
	if r == nil {
		return nil
	}
	return &Gauges{r.add(name, help, gauge, labels...)}
}

// Set gives the one with these labels a value.
func (g *Gauges) Set(v float64, values ...string) {
	if g == nil {
		return
	}
	s := g.f.with(values)
	s.n.Store(math.Float64bits(v))
	s.known.Store(true)
}

// SetAll sets one for each value of its only label: 0 for those that count
// doesn't have, and the sum of those that the label doesn't have as Other.
func (g *Gauges) SetAll(count map[string]int) {
	if g == nil {
		return
	}
	values := g.f.labels[0].Values
	other := 0
	for v, n := range count {
		if !slices.Contains(values, v) || v == Other {
			other += n
		}
	}
	for _, v := range values {
		if v != Other {
			g.Set(float64(count[v]), v)
		}
	}
	g.Set(float64(other), Other)
}

// Forget has none of them shown until they are set again: what is not known is
// not 0.
func (g *Gauges) Forget() {
	if g == nil {
		return
	}
	g.f.mu.RLock()
	defer g.f.mu.RUnlock()
	for _, s := range g.f.series {
		s.known.Store(false)
	}
}

// ---- Histograms ----

// Histogram counts durations by how long they are.
type Histogram struct {
	s      *series
	bounds []float64
}

// Observe counts one that took d.
func (h *Histogram) Observe(d time.Duration) {
	if h == nil {
		return
	}
	sec := d.Seconds()
	i := 0
	for i < len(h.bounds) && sec > h.bounds[i] {
		i++
	}
	h.s.counts[i].Add(1)
	h.s.sum.Add(int64(max(d, 0)))
}

// Histograms are those of one name, by their labels.
type Histograms struct{ f *family }

// Histogram makes a family of histograms with these upper bounds, in seconds.
func (r *Registry) Histogram(name, help string, bounds []float64, labels ...Label) *Histograms {
	if r == nil {
		return nil
	}
	f := r.add(name, help, histogram, labels...)
	f.bounds = bounds
	f.all()
	return &Histograms{f}
}

// With is the histogram with these values of the labels.
func (h *Histograms) With(values ...string) *Histogram {
	if h == nil {
		return nil
	}
	return &Histogram{h.f.with(values), h.f.bounds}
}

// ---- The process that takes over ----

// Snapshot is what a process and those before it counted, for the one that takes
// over (docs/ARCHITECTURE.md, "Metrics"). It has no gauges: those are of now.
type Snapshot map[string]Counted

// Counted is one family in a Snapshot.
type Counted struct {
	Bounds []float64       `json:"bounds,omitempty"`
	Series []CountedSeries `json:"series"`
}

// CountedSeries is a counter, or a histogram with its sum as Value.
type CountedSeries struct {
	Labels  []string `json:"labels,omitempty"`
	Value   float64  `json:"value,omitempty"`
	Buckets []uint64 `json:"buckets,omitempty"`
}

// total is what s and the processes before counted. Caller holds f.mu.
func (s *series) total() (value float64, buckets []uint64) {
	if s.counts != nil {
		buckets = make([]uint64, len(s.counts))
		for i := range s.counts {
			buckets[i] = s.counts[i].Load()
			if s.older.buckets != nil {
				buckets[i] += s.older.buckets[i]
			}
		}
		return time.Duration(s.sum.Load()).Seconds() + s.older.value, buckets
	}
	if s.read != nil {
		return s.read() + s.older.value, nil
	}
	return float64(s.n.Load()) + s.older.value, nil
}

// Snapshot returns all that was counted.
func (r *Registry) Snapshot() Snapshot {
	out := Snapshot{}
	if r == nil {
		return out
	}
	for _, f := range r.list() {
		if f.kind == gauge || f.own {
			continue
		}
		c := Counted{Bounds: f.bounds}
		f.mu.RLock()
		for _, s := range f.series {
			v, buckets := s.total()
			if v != 0 || slices.ContainsFunc(buckets, func(n uint64) bool { return n > 0 }) {
				c.Series = append(c.Series, CountedSeries{Labels: s.labels, Value: v, Buckets: buckets})
			}
		}
		f.mu.RUnlock()
		if len(c.Series) > 0 {
			out[f.name] = c
		}
	}
	return out
}

// SetOlder says what the process before this one, and those before that, have
// counted by now. It goes on counting while it has something open, so this comes
// again and again; what was told before never gets less. What this version
// doesn't know is left out.
func (r *Registry) SetOlder(snap Snapshot) {
	if r == nil {
		return
	}
	for name, c := range snap {
		r.mu.Lock()
		f := r.byName[name]
		r.mu.Unlock()
		if f == nil || f.kind == gauge || f.own || !slices.Equal(f.bounds, c.Bounds) {
			continue
		}
		f.mu.Lock()
		now := map[*series]older{}
		for _, in := range c.Series {
			if len(in.Labels) != len(f.labels) || f.kind == histogram && len(in.Buckets) != len(f.bounds)+1 {
				continue
			}
			s := f.make(in.Labels) // several may be the same Other here
			o := now[s]
			o.value += in.Value
			if f.kind == histogram {
				if o.buckets == nil {
					o.buckets = make([]uint64, len(in.Buckets))
				}
				for i, n := range in.Buckets {
					o.buckets[i] += n
				}
			}
			now[s] = o
		}
		for s, o := range now {
			s.older.value = max(s.older.value, o.value)
			for i, n := range s.older.buckets {
				o.buckets[i] = max(o.buckets[i], n)
			}
			s.older.buckets = o.buckets
		}
		f.mu.Unlock()
	}
}

// ---- The text ----

// OnScrape has do run before each answer, to set the gauges.
func (r *Registry) OnScrape(do func(context.Context)) {
	if r != nil {
		r.scraping.Lock()
		defer r.scraping.Unlock()
		r.before = append(r.before, do)
	}
}

func (r *Registry) list() []*family {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.families)
}

// Text is everything in the text format of Prometheus, version 0.0.4.
func (r *Registry) Text(ctx context.Context) []byte {
	r.scraping.Lock()
	defer r.scraping.Unlock()
	for _, do := range r.before {
		do(ctx)
	}
	var b bytes.Buffer
	families := r.list()
	slices.SortFunc(families, func(x, y *family) int { return cmp.Compare(x.name, y.name) })
	for _, f := range families {
		f.text(&b)
	}
	return b.Bytes()
}

var helpEscape = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func (f *family) text(b *bytes.Buffer) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	began := false
	for _, key := range slices.Sorted(maps.Keys(f.series)) {
		s := f.series[key]
		if (f.kind == gauge || f.own) && !s.known.Load() {
			continue
		}
		if !began {
			began = true
			b.WriteString("# HELP " + f.name + " " + helpEscape.Replace(f.help) + "\n# TYPE " + f.name + " " + string(f.kind) + "\n")
		}
		if f.kind == gauge || f.own {
			f.line(b, "", s.labels, "", math.Float64frombits(s.n.Load()))
			continue
		}
		v, buckets := s.total()
		if f.kind == counter {
			f.line(b, "", s.labels, "", v)
			continue
		}
		var n uint64
		for i, c := range buckets {
			n += c
			le := "+Inf"
			if i < len(f.bounds) {
				le = number(f.bounds[i])
			}
			f.line(b, "_bucket", s.labels, le, float64(n))
		}
		f.line(b, "_sum", s.labels, "", v)
		f.line(b, "_count", s.labels, "", float64(n))
	}
}

func (f *family) line(b *bytes.Buffer, suffix string, values []string, le string, v float64) {
	b.WriteString(f.name)
	b.WriteString(suffix)
	sep := byte('{')
	label := func(name, value string) {
		b.WriteByte(sep)
		sep = ','
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(labelEscape.Replace(value))
		b.WriteByte('"')
	}
	for i, l := range f.labels {
		label(l.Name, values[i])
	}
	if le != "" {
		label("le", le)
	}
	if sep == ',' {
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(number(v))
	b.WriteByte('\n')
}

var labelEscape = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func number(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// scrapeLimit is below the 10 s that Prometheus waits by default.
const scrapeLimit = 8 * time.Second

// Handler serves the text at /metrics, and nothing else.
func (r *Registry) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /metrics", func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), scrapeLimit)
		defer cancel()
		text := r.Text(ctx)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(text)))
		_, _ = w.Write(text)
	})
	return m
}

package metrics

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
)

// Kinds of a Family.
const (
	KindCounter   = string(counter)
	KindGauge     = string(gauge)
	KindHistogram = string(histogram)
)

// Family is one metric with its series, as Collect gives them, for another
// format than that of Prometheus (OTLP).
type Family struct {
	Name, Help, Kind string
	Labels           []string
	Bounds           []float64 // of a histogram, in seconds
	Series           []Series
}

// Series is the value of a counter or a gauge, or a histogram with its sum as
// Value and the count in each bucket; the last is above all bounds.
type Series struct {
	Labels  []string
	Value   float64
	Buckets []uint64
}

// Collect is what Text shows, as data. It sets the gauges first, as a scrape does.
func (r *Registry) Collect(ctx context.Context) []Family {
	if r == nil {
		return nil
	}
	r.scraping.Lock()
	defer r.scraping.Unlock()
	for _, do := range r.before {
		do(ctx)
	}
	families := r.list()
	slices.SortFunc(families, func(x, y *family) int { return cmp.Compare(x.name, y.name) })
	out := make([]Family, 0, len(families))
	for _, f := range families {
		out = append(out, f.collect())
	}
	return out
}

func (f *family) collect() Family {
	fam := Family{Name: f.name, Help: f.help, Kind: string(f.kind), Bounds: f.bounds}
	for _, l := range f.labels {
		fam.Labels = append(fam.Labels, l.Name)
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, key := range slices.Sorted(maps.Keys(f.series)) {
		s := f.series[key]
		if f.kind == gauge || f.own {
			if s.known.Load() {
				fam.Series = append(fam.Series, Series{Labels: s.labels, Value: math.Float64frombits(s.n.Load())})
			}
			continue
		}
		v, buckets := s.total()
		fam.Series = append(fam.Series, Series{Labels: s.labels, Value: v, Buckets: buckets})
	}
	return fam
}

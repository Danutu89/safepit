package telemetry

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

// sampler decides which traces are sent, as OTEL_TRACES_SAMPLER says.
type sampler struct {
	name   string
	ratio  float64 // of the root: 1 always, 0 never
	parent bool    // a span with a parent follows it
}

// newSampler reads OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG. The default
// is parentbased_always_on, that of OpenTelemetry.
func newSampler(name, arg string) (sampler, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = "parentbased_always_on"
	}
	s := sampler{name: name}
	base, parent := strings.CutPrefix(name, "parentbased_")
	s.parent = parent
	switch base {
	case "always_on":
		s.ratio = 1
	case "always_off":
		s.ratio = 0
	case "traceidratio":
		s.ratio = 1
		if arg = strings.TrimSpace(arg); arg != "" {
			r, err := strconv.ParseFloat(arg, 64)
			if err != nil || r < 0 || r > 1 {
				return s, fmt.Errorf("OTEL_TRACES_SAMPLER_ARG %q: want a number from 0 to 1", arg)
			}
			s.ratio = r
		}
	default:
		return s, fmt.Errorf("OTEL_TRACES_SAMPLER %q: want always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio", name)
	}
	return s, nil
}

// sample decides for a span with this parent (zero for a root) in trace t.
func (s sampler) sample(parent SpanContext, t TraceID) bool {
	if s.parent && parent.IsValid() {
		return parent.Sampled
	}
	switch {
	case s.ratio >= 1:
		return true
	case s.ratio <= 0:
		return false
	}
	// As the other OpenTelemetry SDKs: the same trace is sampled everywhere.
	return binary.BigEndian.Uint64(t[8:16])>>1 < uint64(s.ratio*(1<<63))
}

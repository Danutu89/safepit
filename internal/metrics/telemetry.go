package metrics

import (
	"sync"
	"time"
)

// operationBounds are those of safepit_operation_duration_seconds: from the
// restore of a snapshot in milliseconds to the copy of a large disk.
var operationBounds = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

// Telemetry is what is counted for and of OpenTelemetry (docs/METRICS.md).
type Telemetry struct {
	steps *Histograms
	items *Counters

	mu    sync.Mutex
	known map[string]bool // operations that have a series
}

// maxOperations bounds the operations of safepit_operation_duration_seconds.
// Their names come from the code, with the methods of HTTP bounded; this is the
// net under it, should a name ever carry what a client sent.
const maxOperations = 256

// Signals and results of safepit_telemetry_items_total.
var (
	TelemetrySignals = []string{"traces", "metrics", "logs"}
	TelemetryResults = []string{"sent", "failed", "dropped"}
)

// NewTelemetry makes the metrics of telemetry.
func NewTelemetry(r *Registry) *Telemetry {
	if r == nil {
		return nil
	}
	return &Telemetry{
		known: map[string]bool{"other": true},
		steps: r.Histogram("safepit_operation_duration_seconds",
			"What each step of an operation took, as the spans of its traces: the node's operations, the runtime, the guest, S3, the egress proxy, MCP tools.",
			operationBounds, Label{Name: "operation"}, Label{"result", []string{"ok", "error"}}),
		items: r.Counter("safepit_telemetry_items_total",
			"What was sent over OTLP: spans, exports of metrics and log records; dropped when the queue was full.",
			Label{"signal", TelemetrySignals}, Label{"result", TelemetryResults}),
	}
}

// Step counts one step that took d.
func (t *Telemetry) Step(operation, result string, d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.known[operation] {
		if len(t.known) >= maxOperations {
			operation = "other"
		} else {
			t.known[operation] = true
		}
	}
	t.mu.Unlock()
	t.steps.With(operation, result).Observe(d)
}

// Items has the counters of what was sent read from read.
func (t *Telemetry) Items(read func(signal, result string) float64) {
	if t == nil {
		return
	}
	for _, s := range TelemetrySignals {
		for _, res := range TelemetryResults {
			t.items.Read(func() float64 { return read(s, res) }, s, res)
		}
	}
}

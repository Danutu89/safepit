package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// report is the JSON file of one "run".
type report struct {
	Schema  int       `json:"schema"`
	Commit  string    `json:"commit"`
	Dirty   bool      `json:"dirty,omitempty"`
	Started time.Time `json:"started"`
	TookSec float64   `json:"took_sec"`
	Machine machine   `json:"machine"`
	Runtime string    `json:"runtime"`
	Store   string    `json:"store"` // kind only, never the DSN
	Rounds  int       `json:"rounds"`
	Budget  string    `json:"budget"`
	Note    string    `json:"note,omitempty"`
	Results []*result `json:"results"`
}

type machine struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	CPUs   int    `json:"cpus"` // that Go may use
	Model  string `json:"model,omitempty"`
	Memory uint64 `json:"memory"`
	Go     string `json:"go"`
}

// result is one scenario. Every round ran on a server process of its own, so
// the rounds are independent and their spread is the noise of the machine.
type result struct {
	Name     string               `json:"name"`
	Ops      int                  `json:"ops"`
	Errors   int                  `json:"errors"`
	FirstErr string               `json:"first_error,omitempty"`
	Rounds   []map[string]float64 `json:"rounds"`
}

func (r *result) values(metric string) []float64 {
	var out []float64
	for _, round := range r.Rounds {
		if v, ok := round[metric]; ok {
			out = append(out, v)
		}
	}
	return out
}

// metrics in the order they are shown.
var metrics = []struct {
	name, unit string
	higher     bool // is better
	exact      bool // counted, not timed: moves little with the load of the machine
}{
	{name: "p50_ms", unit: "ms"},
	{name: "p95_ms", unit: "ms"},
	{name: "p99_ms", unit: "ms"},
	{name: "ops_s", unit: "/s", higher: true},
	{name: "mb_s", unit: "MB/s", higher: true},
	{name: "cpu_us_op", unit: "µs"},
	{name: "group_cpu_us_op", unit: "µs"},
	{name: "allocs_op", unit: "", exact: true},
	{name: "alloc_kb_op", unit: "KiB", exact: true},
	{name: "disk_kb_op", unit: "KiB", exact: true},
	{name: "device_kb_op", unit: "KiB", exact: true},
	{name: "rss_kb", unit: "KiB", exact: true},
	{name: "mem_kb", unit: "KiB", exact: true},
	{name: "ready_pct", unit: "%", higher: true, exact: true},
}

func loadReport(path string) (*report, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r report
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if r.Schema != 1 {
		return nil, fmt.Errorf("%s: schema %d, this tool reads 1", path, r.Schema)
	}
	return &r, nil
}

// loadPooled joins the rounds of several reports of the same configuration.
func loadPooled(paths string) (*report, error) {
	var all *report
	for p := range strings.SplitSeq(paths, ",") {
		r, err := loadReport(p)
		if err != nil {
			return nil, err
		}
		if all == nil {
			all = r
			continue
		}
		if r.Runtime != all.Runtime || r.Store != all.Store || r.Commit != all.Commit {
			return nil, fmt.Errorf("%s is of %s/%s at %s, the first one of %s/%s at %s: they cannot be pooled",
				p, r.Runtime, r.Store, r.Commit, all.Runtime, all.Store, all.Commit)
		}
		for _, res := range r.Results {
			i := slices.IndexFunc(all.Results, func(o *result) bool { return o.Name == res.Name })
			if i < 0 {
				all.Results = append(all.Results, res)
				continue
			}
			o := all.Results[i]
			o.Rounds = append(o.Rounds, res.Rounds...)
			o.Ops += res.Ops
			o.Errors += res.Errors
		}
	}
	return all, nil
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := slices.Sorted(slices.Values(v))
	n := len(s)
	return (s[(n-1)/2] + s[n/2]) / 2
}

// percentile is the nearest-rank percentile of sorted samples.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

// spread is (max-min)/median, in percent.
func spread(v []float64) float64 {
	m := median(v)
	if len(v) == 0 || m == 0 {
		return 0
	}
	return (slices.Max(v) - slices.Min(v)) / math.Abs(m) * 100
}

func num(v float64) string {
	switch a := math.Abs(v); {
	case math.IsNaN(v):
		return "-"
	case a >= 100:
		return fmt.Sprintf("%.0f", v)
	case a >= 10:
		return fmt.Sprintf("%.1f", v)
	case a >= 1 || a == 0:
		return fmt.Sprintf("%.2f", v)
	}
	return fmt.Sprintf("%.3f", v)
}

func cmdShow(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("show: one report expected")
	}
	r, err := loadPooled(fs.Arg(0))
	if err != nil {
		return err
	}
	show(r, out)
	return nil
}

// show prints the median of the rounds of each metric; after p50 comes the
// spread of its rounds.
func show(r *report, out io.Writer) {
	fmt.Fprintf(out, "%s %s store=%s %s/%s %s cpus=%d rounds=%d budget=%s took=%.0fs\n",
		r.Commit, r.Runtime, r.Store, r.Machine.OS, r.Machine.Arch, r.Machine.Model, r.Machine.CPUs, r.Rounds, r.Budget, r.TookSec)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprint(w, "scenario\tops\terr\t")
	for _, m := range metrics {
		fmt.Fprintf(w, "%s\t", m.name)
		if m.name == "p50_ms" {
			fmt.Fprint(w, "±%\t")
		}
	}
	fmt.Fprintln(w)
	for _, res := range r.Results {
		fmt.Fprintf(w, "%s\t%d\t%d\t", res.Name, res.Ops, res.Errors)
		for _, m := range metrics {
			v := res.values(m.name)
			fmt.Fprintf(w, "%s\t", num(median(v)))
			if m.name == "p50_ms" {
				fmt.Fprintf(w, "%.0f\t", spread(v))
			}
		}
		fmt.Fprintln(w)
	}
	w.Flush()
	for _, res := range r.Results {
		if res.FirstErr != "" {
			fmt.Fprintf(out, "%s: %d errors, first: %s\n", res.Name, res.Errors, res.FirstErr)
		}
	}
}

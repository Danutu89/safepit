package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The benchmark starts itself as the server, and as a program in the sandboxes:
// here that is the test binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "serve" || os.Args[1] == "guest") || os.Getenv(asBench) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestCompareRounds(t *testing.T) {
	for name, tc := range map[string]struct {
		old, new []float64
		higher   bool
		verdict  string
		gain     float64
		sure     float64
	}{
		"ten times faster":      {[]float64{100, 110, 90, 100, 105}, []float64{10, 9, 8, 10, 11}, false, vBetter, 10, 90. / 11},
		"slower":                {[]float64{10, 9, 8, 10, 11}, []float64{20, 21, 22, 23, 24}, false, vWorse, 10. / 22, 8. / 24},
		"throughput doubled":    {[]float64{10, 10, 10, 10}, []float64{20, 20, 20, 20}, true, vBetter, 2, 2},
		"throughput halved":     {[]float64{20, 20, 20, 20}, []float64{10, 10, 10, 10}, true, vWorse, .5, .5},
		"identical":             {[]float64{5, 5, 5, 5, 5}, []float64{5, 5, 5, 5, 5}, false, vSame, 1, 1},
		"certain but tiny":      {[]float64{100, 100, 100, 100, 100}, []float64{101, 101, 101, 101, 101}, false, vSame, 100. / 101, 100. / 101},
		"hidden in the noise":   {[]float64{10, 30, 12, 28, 20}, []float64{25, 11, 29, 24, 40}, false, vUnclear, 20. / 25, .25},
		"three rounds a side":   {[]float64{100, 100, 100}, []float64{1, 1, 1}, false, vFew, 100, 100},
		"nothing written now":   {[]float64{4, 4, 4, 4}, []float64{0, 0, 0, 0}, false, vBetter, math.Inf(1), math.Inf(1)},
		"something from naught": {[]float64{0, 0, 0, 0}, []float64{4, 4, 4, 4}, false, vWorse, 0, 0},
	} {
		c := compareRounds(tc.old, tc.new, tc.higher, .05)
		if c.Verdict != tc.verdict || c.Gain != tc.gain || c.Sure != tc.sure {
			t.Errorf("%s: %+v, want %s gain %v sure %v", name, c, tc.verdict, tc.gain, tc.sure)
		}
	}
}

func TestMannWhitney(t *testing.T) {
	// The tables: 2/C(n+m, n) without any overlap.
	for _, tc := range []struct {
		n, m int
		want float64
	}{{3, 3, .1}, {4, 4, 2. / 70}, {5, 5, 2. / 252}, {4, 6, 2. / 210}} {
		if got := mannWhitneyFloor(tc.n, tc.m); math.Abs(got-tc.want) > 1e-12 {
			t.Errorf("%d and %d: %v, want %v", tc.n, tc.m, got, tc.want)
		}
	}
	if got := mannWhitney([]float64{1, 1, 1, 1}, []float64{1, 1, 1, 1}); got != 1 {
		t.Errorf("all equal: %v", got)
	}
	a, b := []float64{1, 4, 5, 9, 2}, []float64{3, 6, 7, 8, 10}
	if x, y := mannWhitney(a, b), mannWhitney(b, a); x != y || x != 56./252 { // U = 6
		t.Errorf("the two directions: %v and %v, want 0.222", x, y)
	}
}

func TestPercentileAndMedian(t *testing.T) {
	var s []time.Duration
	for i := range 100 {
		s = append(s, time.Duration(i+1))
	}
	for p, want := range map[float64]time.Duration{.5: 50, .95: 95, .99: 99, 1: 100, 0: 1} {
		if got := percentile(s, p); got != want {
			t.Errorf("p%v = %d, want %d", p*100, got, want)
		}
	}
	if m := median([]float64{9, 1, 4, 2}); m != 3 {
		t.Errorf("median %v", m)
	}
}

func TestDeltaOfACounterThatWentBack(t *testing.T) {
	var d delta
	d.add(reading{ok: true, counters: counters{DiskWritten: 4096, Mallocs: 10}}, reading{ok: true, counters: counters{DiskWritten: 0, Mallocs: 30}})
	m := map[string]float64{}
	d.perOp(m, 2)
	if _, ok := m["disk_kb_op"]; ok || m["allocs_op"] != 10 {
		t.Errorf("%v: a sandbox that ended took its count along", m)
	}
}

func TestCompareReports(t *testing.T) {
	rep := func(name string, errs int, v ...float64) *report {
		r := &result{Name: name, Errors: errs}
		for _, x := range v {
			r.Rounds = append(r.Rounds, map[string]float64{"p50_ms": x})
		}
		return &report{Schema: 1, Results: []*result{r}}
	}
	for name, tc := range map[string]struct {
		old, new *report
		worse    int
		says     string
	}{
		"slower":             {rep("a", 0, 1, 1, 1, 1), rep("a", 0, 2, 2, 2, 2), 1, vWorse},
		"errors are worse":   {rep("a", 0, 1, 1, 1, 1), rep("a", 3), 1, "errors"},
		"a slower machine":   {rep("machine/x", 0, 1, 1, 1, 1), rep("machine/x", 0, 2, 2, 2, 2), 0, "machine itself"},
		"a scenario is gone": {rep("a", 0, 1, 1, 1, 1), rep("b", 0, 1, 1, 1, 1), 0, "only in old"},
	} {
		var out strings.Builder
		if got := compareReports(tc.old, tc.new, []string{"p50_ms"}, .05, false, &out); got != tc.worse || !strings.Contains(out.String(), tc.says) {
			t.Errorf("%s: %d worse, want %d and %q:\n%s", name, got, tc.worse, tc.says, out.String())
		}
	}
}

// TestRun is every default group against a real server, too short to mean
// anything: the scenarios work and count something.
func TestRun(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	// Under -race every process sleeps a second before it exits.
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	out := filepath.Join(t.TempDir(), "r.json")
	err := cmdRun([]string{"-rounds", "1", "-budget", "1ms", "-batch", "2", "-forks", "2", "-data", "1", "-seeds", "10", "-c", "1,2",
		"-groups", "life,warm,ready-off,ready,exec,hibernate,fork,control,tunnel,direct", "-o", out})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := loadReport(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"life/create", "life/create-exec-c2", "warm/create", "warm/create-c10", "ready/create-512M", "ready-off/create-8G-c20", "exec/stream-8MiB", "hibernate/pause-hibernate-data",
		"fork/fork-data-x2", "control/list-own-n10-c1", "control/list-page-n10-c1", "tunnel/true-c2", "direct/true-c2"} {
		i := slices.IndexFunc(rep.Results, func(r *result) bool { return r.Name == name })
		if i < 0 {
			t.Errorf("%s is missing", name)
			continue
		}
		if m := rep.Results[i].Rounds[0]; m["p50_ms"] <= 0 || m["allocs_op"] <= 0 {
			t.Errorf("%s: %v", name, m)
		}
	}
	for _, r := range rep.Results {
		if r.Errors > 0 {
			t.Errorf("%s: %d errors: %s", r.Name, r.Errors, r.FirstErr)
		}
	}
	raw, _ := os.ReadFile(out)
	if !json.Valid(raw) || strings.Contains(string(raw), "sp_") {
		t.Error("the report is not JSON or has a key in it")
	}
}

// The groups that move data: files, a preview, and the proxy, where the sandbox
// runs this program and has to trust a CA made for the run. With profiles, which
// are written for each scenario.
func TestRunData(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	t.Setenv("SAFEPIT_BENCH_POSTGRES", "")
	oldTarget := target
	t.Cleanup(func() { target = oldTarget })
	target.url = ""
	base, err := os.MkdirTemp("", "spb") // short, for the sockets
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	profiles, out := filepath.Join(t.TempDir(), "profiles"), filepath.Join(t.TempDir(), "r.json")
	if err := cmdRun([]string{"-rounds", "1", "-budget", "1ms", "-batch", "2", "-c", "1", "-dir", base, "-profile", profiles, "-note", "a note",
		"-only", "^(machine/|files/(put|get)-1|preview/|egress/(connect|intercept)-reused|egress/none-new)", "-groups", "files,preview,egress", "-o", out}); err != nil {
		t.Fatal(err)
	}
	rep, err := loadReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Note != "a note" || rep.Store != "sqlite" || rep.Runtime != "local" {
		t.Errorf("report of %s on %s, note %q", rep.Runtime, rep.Store, rep.Note)
	}
	want := []string{"files/put-1KiB", "files/get-1KiB", "files/put-1MiB", "files/get-1MiB", "preview/get-c1", "egress/connect-reused-conn", "egress/intercept-reused-conn", "egress/none-new-conn"}
	var got []string
	for _, r := range rep.Results {
		if strings.HasPrefix(r.Name, "machine/") {
			continue
		}
		got = append(got, r.Name)
		if m := r.Rounds[0]; r.Errors > 0 || r.Ops < 3 || m["p50_ms"] <= 0 || strings.HasPrefix(r.Name, "files/") && m["mb_s"] <= 0 {
			t.Errorf("%s: %d errors (%s), %v", r.Name, r.Errors, r.FirstErr, m)
		}
		if _, err := os.Stat(filepath.Join(profiles, strings.ReplaceAll(r.Name, "/", "-")+".0.cpu.pb.gz")); err != nil {
			t.Error(err)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("scenarios %q, want %q", got, want)
	}
	left, err := filepath.Glob(filepath.Join(base, "d*"))
	if err != nil || len(left) != 0 {
		t.Errorf("data directories left: %v, %v", left, err)
	}
}

package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func text(r *Registry) string { return string(r.Text(context.Background())) }

func TestText(t *testing.T) {
	r := New()
	c := r.Counter("safepit_b_total", "Things\nby \\ kind.", Label{"kind", []string{"one", "two", Other}})
	c.With("one").Add(3)
	c.With("who knows").Inc()
	g := r.Gauge("safepit_c", "Now.", Label{"state", []string{"up", Other}})
	r.Gauge("safepit_never_set", "Not shown.")
	g.Set(1.5, "up")
	h := r.Histogram("safepit_a_seconds", "Took.", []float64{.1, 1}, Label{"op", []string{"x"}})
	for _, d := range []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second} {
		h.With("x").Observe(d)
	}
	quoted := r.Gauge("safepit_d", "Quoted.", Label{Name: "route"})
	quoted.Set(1, "a\"b\\c\nd")
	want := `# HELP safepit_a_seconds Took.
# TYPE safepit_a_seconds histogram
safepit_a_seconds_bucket{op="x",le="0.1"} 1
safepit_a_seconds_bucket{op="x",le="1"} 2
safepit_a_seconds_bucket{op="x",le="+Inf"} 3
safepit_a_seconds_sum{op="x"} 2.6
safepit_a_seconds_count{op="x"} 3
# HELP safepit_b_total Things\nby \\ kind.
# TYPE safepit_b_total counter
safepit_b_total{kind="one"} 3
safepit_b_total{kind="other"} 1
safepit_b_total{kind="two"} 0
# HELP safepit_c Now.
# TYPE safepit_c gauge
safepit_c{state="up"} 1.5
# HELP safepit_d Quoted.
# TYPE safepit_d gauge
safepit_d{route="a\"b\\c\nd"} 1
`
	if got := text(r); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if g.Forget(); strings.Contains(text(r), "safepit_c{") {
		t.Error("a gauge that was forgotten is still there")
	}
}

// Whatever a label is given, the number of series stays bounded.
func TestLabelsAreBounded(t *testing.T) {
	r := New()
	closed := r.Counter("safepit_closed_total", "", Label{"kind", []string{"a", Other}})
	open := r.Counter("safepit_open_total", "", Label{Name: "route"})
	for i := range 5000 {
		closed.With(fmt.Sprint("sb", i)).Inc()
		open.With(fmt.Sprint("r", i)).Inc()
	}
	got := text(r)
	if n := strings.Count(got, "safepit_closed_total{"); n != 2 {
		t.Errorf("%d series of a label with 2 values", n)
	}
	if n := strings.Count(got, "safepit_open_total{"); n != maxOpenValues+1 {
		t.Errorf("%d series of a label without values, want %d", n, maxOpenValues+1)
	}
	if !strings.Contains(got, fmt.Sprintf("safepit_open_total{route=\"other\"} %d\n", 5000-maxOpenValues)) {
		t.Error("what is over the bound is not counted as other")
	}
}

// Without a registry nothing is there, and nothing breaks.
func TestNil(t *testing.T) {
	var r *Registry
	r.OnScrape(nil)
	r.SetOlder(Snapshot{"x": {}})
	if len(r.Snapshot()) != 0 {
		t.Error("nil counted something")
	}
	r.Counter("a", "").With().Inc()
	r.Counter("a", "").Read(nil)
	r.Gauge("a", "").Set(1)
	r.Gauge("a", "").SetAll(nil)
	r.Gauge("a", "").Forget()
	r.Histogram("a", "", nil).With().Observe(1)
	r.CounterFunc("a", "", nil)
	AddProcess(r, "v", time.Now())
	AddHost(r, "", 0)
	AddBackup(r, "x")
	OpenConnections(r).SetAll(nil)
	g, n := NewGateway(r), NewNode(r)
	g.Lost("")
	g.RelayedIn()
	g.RelayedOut(time.Now(), nil)
	n.Lost("")
	n.Traffic(1, 1)
	n.Egress(1, 1)
	var err error
	n.Time("create")(&err)
	if g != nil || n != nil || NewDB(r) != nil || NewObjects(r) != nil {
		t.Error("nil made something")
	}
}

// counters is a registry as a process has it, with some that this version may
// not have.
func counters(bounds ...float64) (*Registry, *Counters, *Histograms) {
	r := New()
	return r, r.Counter("safepit_n_total", "", Label{"kind", []string{"a", "b", Other}}), r.Histogram("safepit_t_seconds", "", bounds)
}

func overLink(t *testing.T, s Snapshot) (out Snapshot) {
	t.Helper()
	b, err := json.Marshal(s)
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCountersGoOnInTheNextProcess(t *testing.T) {
	first, n1, h1 := counters(1, 2)
	n1.With("a").Add(10)
	h1.With().Observe(1500 * time.Millisecond)
	cpu := 7.5
	first.CounterFunc("safepit_cpu_total", "", func() float64 { return cpu })
	first.MachineCounter("safepit_machine_total", "").Set(1000)
	first.Gauge("safepit_g", "").Set(5)

	second, n2, h2 := counters(1, 2)
	second.CounterFunc("safepit_cpu_total", "", func() float64 { return 1 })
	second.MachineCounter("safepit_machine_total", "").Set(1001)
	second.SetOlder(overLink(t, first.Snapshot()))
	n2.With("a").Add(2)
	h2.With().Observe(time.Second)
	for range 2 { // to hear the same again changes nothing
		second.SetOlder(overLink(t, first.Snapshot()))
	}
	has := func(r *Registry, lines ...string) {
		t.Helper()
		got := text(r)
		for _, l := range lines {
			if !strings.Contains(got, l+"\n") {
				t.Errorf("no %q in\n%s", l, got)
			}
		}
	}
	has(second, `safepit_n_total{kind="a"} 12`, `safepit_n_total{kind="b"} 0`, `safepit_t_seconds_bucket{le="1"} 1`, `safepit_t_seconds_bucket{le="2"} 2`,
		`safepit_t_seconds_sum 2.5`, `safepit_t_seconds_count 2`, `safepit_cpu_total 8.5`, `safepit_machine_total 1001`)
	if strings.Contains(text(second), "safepit_g") {
		t.Error("a gauge came over")
	}

	// The first goes on counting, and says less only if something went wrong.
	n1.With("a").Add(5)
	late := overLink(t, first.Snapshot())
	second.SetOlder(late)
	second.SetOlder(Snapshot{"safepit_n_total": {Series: []CountedSeries{{Labels: []string{"a"}, Value: 1}}}})
	second.SetOlder(Snapshot{})
	has(second, `safepit_n_total{kind="a"} 17`)

	// A third has all of both.
	third, _, _ := counters(1, 2)
	third.SetOlder(overLink(t, second.Snapshot()))
	has(third, `safepit_n_total{kind="a"} 17`, `safepit_t_seconds_count 2`)
}

// Another version may count other things, with other labels and bounds.
func TestCountersOfAnotherVersion(t *testing.T) {
	r, _, _ := counters(1, 2)
	r.SetOlder(Snapshot{
		"safepit_gone_total": {Series: []CountedSeries{{Value: 1}}},
		"safepit_n_total": {Series: []CountedSeries{{Labels: []string{"x"}, Value: 3}, {Labels: []string{"y"}, Value: 4},
			{Labels: []string{"a", "b"}, Value: 100}, {Value: 100}}},
		"safepit_t_seconds": {Bounds: []float64{1, 5}, Series: []CountedSeries{{Buckets: []uint64{1, 1, 1}, Value: 9}}},
	})
	r.SetOlder(Snapshot{"safepit_t_seconds": {Bounds: []float64{1, 2}, Series: []CountedSeries{{Buckets: []uint64{1}, Value: 9}}}})
	got := text(r)
	if !strings.Contains(got, `safepit_n_total{kind="other"} 7`+"\n") || strings.Contains(got, "100") || strings.Contains(got, "gone") ||
		!strings.Contains(got, "safepit_t_seconds_count 0\n") {
		t.Errorf("got\n%s", got)
	}
}

func TestHandler(t *testing.T) {
	r := New()
	r.Counter("safepit_x_total", "").With().Inc()
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	for path, want := range map[string]int{"/metrics": 200, "/": 404, "/debug/pprof/": 404} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
		if want == 200 && (!strings.Contains(string(b), "safepit_x_total 1\n") || resp.Header.Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8") {
			t.Errorf("%s: %q %q", path, resp.Header.Get("Content-Type"), b)
		}
	}
	if resp, err := http.Post(srv.URL+"/metrics", "", nil); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %v %v", resp, err)
	}
}

func TestAtTheSameTime(t *testing.T) {
	r, n, h := counters(1)
	g := NewGateway(r)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 500 {
				n.With("a").Inc()
				h.With().Observe(time.Second)
				g.Route(fmt.Sprint("GET /", j%20)).Answered(200, 0)
				if i == 0 && j%50 == 0 {
					r.SetOlder(r.Snapshot())
					text(r)
				}
			}
		}()
	}
	wg.Wait()
	if v := n.With("a").s.n.Load(); v != 4000 {
		t.Errorf("counted %d of 4000", v)
	}
}

func TestObjects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, "hello")
	}))
	r := New()
	hc := &http.Client{Transport: NewObjects(r).Transport(http.DefaultTransport)}
	resp, err := hc.Get(srv.URL + "/secret-bucket/key")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp, err = hc.Post(srv.URL, "", strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	hc.Head(srv.URL)
	srv.Close()
	hc.CloseIdleConnections()
	if _, err := hc.Get(srv.URL); err == nil {
		t.Fatal("the server is still there")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, "PUT", srv.URL, nil)
	hc.Do(req)
	got := text(r)
	for _, l := range []string{`safepit_s3_requests_total{method="GET",code="2xx"} 1`, `safepit_s3_requests_total{method="GET",code="failed"} 1`,
		`safepit_s3_requests_total{method="HEAD",code="4xx"} 1`, `safepit_s3_requests_total{method="PUT",code="failed"} 0`,
		`safepit_s3_bytes_total{direction="in"} 5`, `safepit_s3_bytes_total{direction="out"} 3`, `safepit_s3_request_duration_seconds_count{method="POST"} 1`} {
		if !strings.Contains(got, l+"\n") {
			t.Errorf("no %q in\n%s", l, got)
		}
	}
	if strings.Contains(got, "bucket/") || strings.Contains(got, "127.0.0.1") {
		t.Error("an address of the store is in the metrics")
	}
}

func TestHost(t *testing.T) {
	root := t.TempDir()
	for path, s := range map[string]string{
		"proc/meminfo": "MemTotal:       1000 kB\nMemFree:  1 kB\nMemAvailable:    400 kB\n",
		"proc/stat":    "cpu  100 0 100 700 100 0 0 0 50 0\ncpu0 1 1 1 1 1\n",
		"proc/net/route": "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
			"eth0\t00000000\t0100000A\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
			"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n",
		"proc/net/ipv6_route": strings.Repeat("0", 32) + " 00 " + strings.Repeat("0", 32) + " 00 fe800000000000000000000000000001 00000400 1 0 00000003 eth0\n" +
			strings.Repeat("0", 32) + " 00 " + strings.Repeat("0", 32) + " 00 " + strings.Repeat("0", 32) + " ffffffff 1 0 00200200 lo\n",
		"proc/net/dev": "Inter-|   Receive |  Transmit\n face |bytes packets\n" +
			"    lo: 9 1 0 0 0 0 0 0 9 1 0 0 0 0 0 0\n  eth0:5000 1 0 0 0 0 0 0 7000 1 0 0 0 0 0 0\ndocker0: 1 1 0 0 0 0 0 0 1 1 0 0 0 0 0 0\n",
		"sys/class/net/eth0/speed": "1000\n",
	} {
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := New()
	addHost(r, root, 0, root)
	got := text(r)
	for _, l := range []string{"safepit_node_memory_total_bytes 1024000", "safepit_node_memory_available_bytes 409600",
		`safepit_node_cpu_seconds_total{mode="busy"} 2`, `safepit_node_cpu_seconds_total{mode="idle"} 8`,
		`safepit_node_network_bytes_total{direction="in"} 5000`, `safepit_node_network_bytes_total{direction="out"} 7000`,
		"safepit_node_network_speed_bytes_per_second 125000000", "# TYPE safepit_node_network_bytes_total counter"} {
		if !strings.Contains(got, l+"\n") {
			t.Errorf("no %q in\n%s", l, got)
		}
	}
	if !strings.Contains(got, "safepit_node_disk_total_bytes ") || strings.Contains(got, "eth0") {
		t.Errorf("got\n%s", got)
	}
	// A VM's port has no speed.
	if err := os.WriteFile(filepath.Join(root, "sys/class/net/eth0/speed"), []byte("-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text(r), "speed_bytes_per_second ") {
		t.Error("a speed that nobody knows")
	}
	// Its operator does, and knows better than a machine that says 1000.
	for _, says := range []string{"-1\n", "1000\n"} {
		if err := os.WriteFile(filepath.Join(root, "sys/class/net/eth0/speed"), []byte(says), 0o644); err != nil {
			t.Fatal(err)
		}
		r := New()
		addHost(r, root, 20_000, root)
		for range 2 {
			if got := text(r); !strings.Contains(got, "safepit_node_network_speed_bytes_per_second 2500000000\n") || !strings.Contains(got, `safepit_node_network_bytes_total{direction="in"} 5000`) {
				t.Errorf("--port-speed 20000 on a machine that says %q:\n%s", says, got)
			}
		}
	}
}

func TestBackup(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), "stamp")
	r := New()
	AddBackup(r, stamp)
	if got := text(r); !strings.Contains(got, "safepit_backup_timestamp_seconds 0\n") {
		t.Errorf("without a backup:\n%s", got)
	}
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(stamp, at, at); err != nil {
		t.Fatal(err)
	}
	if got := text(r); !strings.Contains(got, "safepit_backup_timestamp_seconds 1700000000\n") {
		t.Errorf("with one:\n%s", got)
	}
}

// However many names of operations come, the histogram has a bounded number of
// series.
func TestTelemetryOperationsBounded(t *testing.T) {
	r := New()
	tm := NewTelemetry(r)
	for i := range 5 * maxOperations {
		tm.Step(fmt.Sprintf("egress M%d", i), "ok", time.Millisecond)
	}
	for _, f := range r.Collect(t.Context()) {
		if f.Name != "safepit_operation_duration_seconds" {
			continue
		}
		if n := len(f.Series); n > maxOperations {
			t.Fatalf("%d series of operations", n)
		}
		return
	}
	t.Fatal("no safepit_operation_duration_seconds")
}

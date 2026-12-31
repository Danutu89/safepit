package app

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func scrape(t *testing.T, url string) map[string]float64 {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics: %d %v", resp.StatusCode, err)
	}
	out := map[string]float64{}
	for line := range strings.Lines(string(b)) {
		if i := strings.LastIndexByte(line, ' '); !strings.HasPrefix(line, "#") {
			if out[line[:i]], err = strconv.ParseFloat(strings.TrimSpace(line[i+1:]), 64); err != nil {
				t.Fatal(err)
			}
		}
	}
	return out
}

// counting reports whether a series may never get less.
func counting(name string) bool {
	name, _, _ = strings.Cut(name, "{")
	return strings.HasSuffix(name, "_total") || strings.HasSuffix(name, "_bucket") || strings.HasSuffix(name, "_sum") || strings.HasSuffix(name, "_count")
}

// The port of the metrics goes to the new process with the others, and no
// counter goes back: not at the handover, not while the old process still has a
// command, and not once it is gone.
func TestMetricsGoOnInTheNextProcess(t *testing.T) {
	s, first := newServer(t, func(c *Config) { c.MetricsListen = "127.0.0.1:0" })
	id := s.create(first.URL)
	url := first.MetricsURL

	last := map[string]float64{}
	look := func() map[string]float64 {
		t.Helper()
		now := scrape(t, url)
		for name, v := range last {
			if n, ok := now[name]; counting(name) && (!ok || n < v) {
				t.Errorf("%s went from %v to %v (%v)", name, v, n, ok)
			}
		}
		last = now
		return now
	}
	const creates = `safepit_http_requests_total{route="POST /v1/sandboxes",code="2xx"}`
	const execOut = `safepit_http_bytes_total{kind="exec",direction="out"}`
	if v := look()[creates]; v != 1 {
		t.Fatalf("%v creates, want 1", v)
	}

	// A command whose output goes on through the old process.
	gate := filepath.Join(t.TempDir(), "gate")
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := s.guest(first.URL, id, hcOnce()).ExecStream(t.Context(),
			proto.ExecRequest{Shell: "echo start; while [ ! -e " + gate + " ]; do sleep 0.02; done; head -c 200000 /dev/zero | tr '\\0' x; echo; echo written; while [ ! -e " + gate + "2 ]; do sleep 0.02; done"},
			func(ev proto.ExecEvent) { io.WriteString(w, ev.Data) })
		w.Close()
		done <- err
	}()
	out := bufio.NewReader(r)
	if l, err := out.ReadString('\n'); err != nil || l != "start\n" {
		t.Fatalf("%q %v", l, err)
	}

	second, err := s.next(TakeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if second.MetricsURL != url {
		t.Fatalf("the metrics are at %s, not %s", second.MetricsURL, url)
	}
	retired := make(chan struct{})
	go func() { <-first.HandedOver(); first.Retire(context.Background()); close(retired) }()
	s.create(second.URL)
	now := look()
	if now[creates] != 2 {
		t.Errorf("%v creates after the handover, want 2", now[creates])
	}
	if now["safepit_replaced_processes"] != 1 || now[`safepit_open_connections{kind="exec"}`] != 1 {
		t.Errorf("%v older processes with %v commands, want 1 and 1", now["safepit_replaced_processes"], now[`safepit_open_connections{kind="exec"}`])
	}
	if now[`safepit_node_sandboxes{state="running"}`] != 2 {
		t.Errorf("%v sandboxes run, want 2", now[`safepit_node_sandboxes{state="running"}`])
	}

	// What the old process still sends is seen in the new one.
	before := now[execOut]
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for l := ""; l != "written\n"; {
		if l, err = out.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	if got := look()[execOut] - before; got < 200_000 {
		t.Errorf("%v bytes that the old process sent, want at least 200000", got)
	}

	// Its last word is there when it is gone.
	if err := os.WriteFile(gate+"2", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, out)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-retired:
	case <-time.After(20 * time.Second):
		t.Fatal("the old process did not end")
	}
	final := first.cfg.metrics.Snapshot()
	waitUntil(t, "the new process knows that the old one has ended", func() bool { return second.older.Load() == nil })
	now = look()
	for name, c := range final {
		for _, series := range c.Series {
			if len(series.Labels) == 0 && name != "process_cpu_seconds_total" && len(series.Buckets) == 0 && now[name] < series.Value {
				t.Errorf("%s = %v, the old process alone had %v", name, now[name], series.Value)
			}
		}
	}

	// And one more, which has the counts of both.
	third, err := s.next(TakeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.create(third.URL)
	if v := look()[creates]; v != 3 {
		t.Errorf("%v creates in the third process, want 3", v)
	}
}

// The next process may have the metrics elsewhere, or none.
func TestMetricsListenChangesWithAHandover(t *testing.T) {
	s, first := newServer(t, func(c *Config) { c.MetricsListen = "127.0.0.1:0" })
	s.create(first.URL)
	s.cfg.MetricsListen = "" // another address would be another free port
	second, err := s.next(TakeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	go first.Retire(context.Background())
	if second.MetricsURL != "" {
		t.Errorf("metrics at %s", second.MetricsURL)
	}
	if resp, err := http.Get(first.MetricsURL); err == nil {
		resp.Body.Close()
		t.Error("the old process still shows metrics")
	}
	waitUntil(t, "the first process is gone", func() bool { return second.older.Load() == nil })
	s.cfg.MetricsListen = "127.0.0.1:0"
	third, err := s.next(TakeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v := scrape(t, third.MetricsURL); v["safepit_gateway_store_up"] != 1 {
		t.Errorf("the third process: store up is %v", v["safepit_gateway_store_up"])
	}
}

// Two servers with one address for their metrics would take turns to answer.
func TestMetricsPortIsNotShared(t *testing.T) {
	s, first := newServer(t, func(c *Config) { c.MetricsListen = "127.0.0.1:0"; c.ReusePort = true })
	cfg := s.cfg
	cfg.DataDir, cfg.Store = t.TempDir(), "memory"
	cfg.MetricsListen = strings.TrimSuffix(strings.TrimPrefix(first.MetricsURL, "http://"), "/metrics")
	if a, err := Start(t.Context(), cfg); err == nil {
		a.Close()
		t.Error("a second server has the same address for its metrics")
	} else if !strings.Contains(err.Error(), "metrics") {
		t.Error(err)
	}
}

// Whatever snapshot.Open returns for a bucket has its requests counted.
func TestS3RequestsAreCounted(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1); w.WriteHeader(404) }))
	defer srv.Close()
	st, err := snapshot.Open("s3://bucket-of-somebody/x?endpoint="+srv.URL, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := metrics.New()
	observeSnapshots(r, st)
	_, _ = st.Get(t.Context(), "key-of-somebody")
	text := string(r.Text(t.Context()))
	if asked.Load() == 0 || !strings.Contains(text, `code="4xx"} `+strconv.FormatInt(asked.Load(), 10)+"\n") {
		t.Errorf("%d requests, and the metrics are\n%s", asked.Load(), text)
	}
	if strings.Contains(text, "somebody") {
		t.Error("the metrics name the bucket or a key")
	}
}

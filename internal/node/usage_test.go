package node

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// meterClock is a clock for the meter of a node, that moves when told.
type meterClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *meterClock) on(n *Node) *meterClock {
	n.meter.now = func() time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.now
	}
	return c
}

func (c *meterClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// counted is what the node has to tell, as "sandbox hour vcpus" and the
// minutes.
func counted(n *Node) map[string]float64 {
	n.meterAll()
	out := map[string]float64{}
	if u := n.meter.news(); u != nil {
		for _, t := range u.Totals {
			out[t.SandboxID+" "+t.Hour.Format("15")+" "+strconv.Itoa(t.VCPUs)] = float64(t.ActiveMs) / 60_000
		}
	}
	return out
}

func wantCounted(t *testing.T, n *Node, want map[string]float64) {
	t.Helper()
	if got := counted(n); !maps.Equal(got, want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
}

// Only a sandbox that runs counts, in the hours when it ran, and in the size
// that it had.
func TestMeterCountsRunning(t *testing.T) {
	ctx := t.Context()
	disk := newHostDisk(t)
	n, rt, _ := disk.start(t, Config{})
	c := (&meterClock{now: time.Date(2027, 1, 10, 9, 50, 0, 0, time.UTC)}).on(n)
	rt.onCreate = nil
	createWithSecrets(t, n, "sb1")
	c.pass(3 * time.Minute)
	wantCounted(t, n, map[string]float64{"sb1 09 2": 3})
	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	c.pass(time.Minute)
	hibernate(t, n, "sb1")
	c.pass(time.Minute)
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	c.pass(130 * time.Minute) // 09:55 to 12:05
	wantCounted(t, n, map[string]float64{"sb1 09 2": 8, "sb1 10 2": 60, "sb1 11 2": 60, "sb1 12 2": 5})

	e, _ := n.get("sb1")
	e.op.Lock()
	s := e.spec.Resized(proto.Size{VCPUs: 3, MemoryMiB: 256, DiskMiB: 9000})
	c.pass(time.Minute)
	e.setSpec(s)
	e.op.Unlock()
	c.pass(2 * time.Minute)
	if _, err := n.Fork(ctx, "sb1", "copy"); err != nil {
		t.Fatal(err)
	}
	c.pass(time.Minute)
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	c.pass(time.Minute)
	want := map[string]float64{"sb1 09 2": 8, "sb1 10 2": 60, "sb1 11 2": 60, "sb1 12 2": 6, "sb1 12 3": 3, "copy 12 3": 2}
	wantCounted(t, n, want)

	// One that ends by itself, up to when that is noticed.
	rt.end("copy", "it stopped by itself")
	n.reap(ctx)
	c.pass(time.Hour)
	wantCounted(t, n, want)

	// What the gateway has is not told again, and goes once its hour is over.
	n.meter.taken(n.meter.news())
	wantCounted(t, n, map[string]float64{})
	if len(n.meter.Rows) != 0 {
		t.Fatalf("still kept: %+v", n.meter.Rows)
	}
}

// Another process goes on with the same count, also after a crash, and a node
// that lost its disk begins one with another name.
func TestMeterOutlivesTheNode(t *testing.T) {
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, Config{})
	start := time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)
	c := (&meterClock{now: start}).on(n)
	createWithSecrets(t, n, "sb1")
	c.pass(5 * time.Minute)
	n.meterAll()
	c.pass(time.Minute) // nobody saved this one
	crashed, _, _ := disk.crashed(t).start(t, Config{})
	(&meterClock{now: start.Add(10 * time.Minute)}).on(crashed)
	wantCounted(t, crashed, map[string]float64{"sb1 09 2": 5})
	if crashed.meter.Source != n.meter.Source {
		t.Error("the same count has another name")
	}

	hibernate(t, n, "sb1")
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	next, _, _ := disk.start(t, Config{})
	c.on(next)
	wantCounted(t, next, map[string]float64{"sb1 09 2": 6})
	if _, err := next.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	c.pass(time.Minute)
	wantCounted(t, next, map[string]float64{"sb1 09 2": 7})
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(disk.state, "usage.json")
	if err := os.WriteFile(file, []byte(`{"source":"x","rows":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	last, _, logs := disk.start(t, Config{})
	if last.meter.Source == "x" || last.meter.Source == n.meter.Source {
		t.Error("a count that can't be read goes on")
	}
	if _, err := os.Stat(file + ".bad"); err != nil || !strings.Contains(logs, "can't be read") {
		t.Errorf("%v: %s", err, logs)
	}
}

// The clock of the machine may jump: how long is right all the same, and an hour
// that the gateway has never begins again at zero.
func TestMeterWhenTheClockJumps(t *testing.T) {
	m := newMeter("", slog.New(slog.NewTextHandler(io.Discard, nil)))
	n := &Node{meter: m, sbx: map[string]*entry{}, cfg: Config{Runtime: &hookRuntime{bindRuntime: newBindRuntime(t)}}, log: m.log}
	c := (&meterClock{now: time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)}).on(n)
	e := n.newEntry("sb1", nil)
	n.sbx["sb1"] = e
	e.setSpec(runtime.Spec{ID: "sb1", VCPUs: 2, MemoryMiB: 256})
	e.state.set(proto.StateRunning)
	c.pass(70 * time.Minute)
	wantCounted(t, n, map[string]float64{"sb1 09 2": 60, "sb1 10 2": 10})
	m.taken(m.news())

	c.pass(-65 * time.Minute) // back to 09:05, which is gone
	if counted(n); len(m.Rows) != 1 {
		t.Fatalf("time that ran backwards was counted: %+v", m.Rows)
	}
	c.pass(5 * time.Minute)
	wantCounted(t, n, map[string]float64{"sb1 10 2": 15})

	// And real clocks: the wall one of this value is a day behind.
	at := time.Now()
	e.metered.since = at
	m.now = func() time.Time { return at.Add(time.Minute) }
	before := m.Rows[0].Active
	if counted(n); m.Rows[0].Active+m.Rows[len(m.Rows)-1].Active < before+time.Minute {
		t.Errorf("a minute is %s", m.Rows[len(m.Rows)-1].Active)
	}
}

// What a sandbox sends and gets through its proxy counts once, whoever has the
// proxy.
func TestMeterCountsTraffic(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write(make([]byte, 5000))
	}))
	defer up.Close()
	n, _ := newHookNode(t, Config{EgressHostAccess: true})
	no := false
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Egress: &proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: &no}}); err != nil {
		t.Fatal(err)
	}
	e, _ := n.get("sb1")
	n.stopProxy(e)
	srv := httptest.NewUnstartedServer(e.proxy)
	srv.Listener = outListener{srv.Listener, e.out}
	srv.Start()
	defer srv.Close()
	proxy, _ := url.Parse(srv.URL)
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	defer hc.CloseIdleConnections()
	send := func() {
		t.Helper()
		req, _ := http.NewRequest("POST", strings.Replace(up.URL, "127.0.0.1", "localhost", 1), strings.NewReader(strings.Repeat("x", 300)))
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if b, _ := io.ReadAll(resp.Body); len(b) != 5000 {
			t.Fatalf("%d %q", resp.StatusCode, b)
		}
	}
	traffic := func() (in, out int64) {
		n.meterAll()
		for _, r := range n.meter.Rows {
			in, out = in+r.In, out+r.Out
		}
		return in, out
	}
	send()
	in, out := traffic()
	if in < 5000 || out < 300 {
		t.Fatalf("in %d, out %d", in, out)
	}
	if again, _ := traffic(); again != in {
		t.Fatalf("counted twice: %d, then %d", in, again)
	}
	send()
	n.end(e) // and what came since the last count
	if in2, out2 := traffic(); in2 != 2*in || out2 != 2*out {
		t.Fatalf("in %d out %d, want twice %d and %d", in2, out2, in, out)
	}
}

// A heartbeat carries the count until the gateway says that it has it; one from
// before usage says nothing.
func TestMeterIsToldUntilTaken(t *testing.T) {
	var mu sync.Mutex
	var got []*proto.NodeUsage
	answer := http.StatusNoContent
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var hb proto.HeartbeatRequest
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			t.Error(err)
		}
		got = append(got, hb.Usage)
		if answer == http.StatusOK {
			json.NewEncoder(w).Encode(proto.HeartbeatResponse{UsageTaken: hb.Usage != nil})
			return
		}
		w.WriteHeader(answer)
	}))
	defer gw.Close()
	n, _ := newHookNode(t, Config{})
	c := (&meterClock{now: time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)}).on(n)
	mustCreate(t, n, "sb1")
	beat := func(status int, want int64) {
		t.Helper()
		mu.Lock()
		answer = status
		mu.Unlock()
		if _, err := n.heartbeatOnce(t.Context(), JoinConfig{GatewayURL: gw.URL}); (err != nil) != (status >= 300) {
			t.Fatal(err)
		}
		u := got[len(got)-1]
		if want == 0 {
			if u != nil {
				t.Fatalf("told %+v", u)
			}
			return
		}
		if u == nil || len(u.Totals) != 1 || u.Totals[0].ActiveMs != want || u.Source != n.meter.Source {
			t.Fatalf("told %+v, want %d ms", u, want)
		}
	}
	c.pass(time.Second)
	beat(http.StatusServiceUnavailable, 1000)
	beat(http.StatusNoContent, 1000)
	c.pass(time.Second)
	beat(http.StatusOK, 2000)
	beat(http.StatusOK, 0)
	c.pass(time.Second)
	beat(http.StatusOK, 3000)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	c.pass(time.Hour)
	beat(http.StatusOK, 0)
	if len(n.meter.Rows) != 0 || len(n.meter.told) != 0 {
		t.Fatalf("an hour that is over is still kept: %+v %v", n.meter.Rows, n.meter.told)
	}
}

// A heartbeat doesn't wait for a disk that holds the count's fsync: it goes
// without the count, which the gateway must not have before the disk does, and
// the next one after the write carries it. Otherwise a node whose disk stalls
// for longer than NodeTTL looks gone, and the gateway refuses to place on it.
func TestHeartbeatDoesNotWaitForTheDisk(t *testing.T) {
	var mu sync.Mutex
	var got []*proto.NodeUsage
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hb proto.HeartbeatRequest
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			t.Error(err)
		}
		mu.Lock()
		got = append(got, hb.Usage)
		mu.Unlock()
		json.NewEncoder(w).Encode(proto.HeartbeatResponse{UsageTaken: hb.Usage != nil})
	}))
	defer gw.Close()
	n, _ := newHookNode(t, Config{})
	n.meter.path = filepath.Join(t.TempDir(), "usage.json")
	c := (&meterClock{now: time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)}).on(n)
	mustCreate(t, n, "sb1")
	c.pass(time.Second)

	stuck := make(chan struct{})
	unstick := sync.OnceFunc(func() { close(stuck) })
	defer unstick()
	n.meter.write = func(path string, b []byte) error {
		<-stuck
		return writeDurable(path, b, os.Rename)
	}
	beat := func() *proto.NodeUsage {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			_, err := n.heartbeatOnce(t.Context(), JoinConfig{GatewayURL: gw.URL})
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(usageSaveWait + 10*time.Second):
			t.Fatal("the heartbeat waits for the disk")
		}
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}
	if u := beat(); u != nil {
		t.Fatalf("told %+v before it is on the disk", u)
	}
	if u := beat(); u != nil { // the same write still hangs: none is started again
		t.Fatalf("told %+v before it is on the disk", u)
	}
	unstick()
	if u := beat(); u == nil || len(u.Totals) != 1 || u.Totals[0].ActiveMs != 1000 {
		t.Fatalf("told %+v once it is on the disk, want 1000 ms", u)
	}
	b, err := os.ReadFile(n.meter.path)
	if err != nil || !strings.Contains(string(b), `"active_ns":1000000000`) {
		t.Fatalf("on the disk: %s %v", b, err)
	}
}

// A gateway that never takes it doesn't fill the node.
func TestMeterIsBounded(t *testing.T) {
	m := newMeter("", slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.mu.Lock()
	for i := range maxUsageRows + 10 {
		m.row(usageKey{sandbox: "sb" + strconv.Itoa(i), hour: int64(i)}).Active = time.Second
	}
	first := m.Rows[0].Hour
	m.mu.Unlock()
	if len(m.Rows) > maxUsageRows || first == 0 || m.Rows[len(m.Rows)-1].Hour != maxUsageRows+9 {
		t.Errorf("%d rows from %d", len(m.Rows), first)
	}
	u := m.news()
	if b, _ := json.Marshal(u); len(u.Totals) != maxUsageTold || len(b) > 700<<10 {
		t.Errorf("%d totals in %d bytes", len(u.Totals), len(b))
	}
}

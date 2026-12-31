package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// rogue is a node of an owner that was changed to ignore every limit: whatever
// it is asked for, it sends as fast as the connection takes it, and reads all it
// is sent. passed is what came through a gateway, at either end.
type rogue struct {
	*machine
	passed atomic.Int64
	floods atomic.Bool
}

func (n *rogue) counted(r io.Reader) {
	b := make([]byte, 64<<10)
	for {
		m, err := r.Read(b)
		n.passed.Add(int64(m))
		if err != nil {
			return
		}
	}
}

func flood(w io.Writer) {
	for b := bytes.Repeat([]byte("x"), 64<<10); ; {
		if _, err := w.Write(b); err != nil {
			return
		}
	}
}

func (n *rogue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case !n.floods.Load():
		n.machine.ServeHTTP(w, r)
	case r.Header.Get("Upgrade") == ptywire.Protocol:
		c, err := ptywire.Upgrade(w, r, ptywire.Protocol)
		if err != nil {
			return
		}
		defer c.Close()
		go func() {
			f := ptywire.Frame{Type: ptywire.Stdout, Data: make([]byte, 32<<10)}
			for ptywire.Write(c, f) == nil {
			}
		}()
		n.counted(c)
	case ws.Requested(r):
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		go flood(c)
		n.counted(rw)
	case r.Method == "PUT":
		n.counted(r.Body)
	default:
		flood(w)
	}
}

// use opens everything that carries data for sandbox id through the gateway at
// url, until stop.
func (n *rogue) use(t *testing.T, url, key, id string) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	hc := &http.Client{Transport: &http.Transport{}}
	call := func(method, path, host string, body io.Reader) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, method, url+path, body)
			if err != nil {
				t.Error(err)
				return
			}
			req.Header.Set("Authorization", "Bearer "+key)
			req.Host = host
			resp, err := hc.Do(req)
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("%s %s: %v", method, path, err)
				}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
				t.Errorf("%s %s: %d %s", method, path, resp.StatusCode, b)
				return
			}
			n.counted(resp.Body)
		}()
	}
	preview := "8080-" + id + ".safepit.test.local"
	box := "/v1/sandboxes/" + id
	call("GET", "/", preview, nil)
	call("GET", box+"/files?path=x", "", nil)
	call("POST", box+"/exec", "", strings.NewReader(`{"shell":"x"}`))
	call("PUT", box+"/files?path=x", "", endless{})
	// A WebSocket of a preview, and a terminal: both ways.
	wg.Add(2)
	go func() {
		defer wg.Done()
		c, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
		if err != nil {
			t.Error(err)
			return
		}
		context.AfterFunc(ctx, func() { c.Close() })
		fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", preview)
		br := bufio.NewReader(c)
		if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 101 {
			t.Errorf("a WebSocket of a preview: %v %v", resp, err)
			return
		}
		go flood(c)
		n.counted(br)
	}()
	go func() {
		defer wg.Done()
		c, err := ws.Dial(ctx, hc.Transport, url+box+"/pty", http.Header{"Authorization": {"Bearer " + key}}, 1<<20)
		if err != nil {
			t.Errorf("a terminal: %v", err)
			return
		}
		context.AfterFunc(ctx, func() { c.Close(1000, "") })
		if err := c.WriteText([]byte(`{}`)); err != nil {
			t.Error(err)
			return
		}
		go func() {
			key := ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdin, Data: make([]byte, 32<<10)})
			for c.Write(key) == nil {
			}
		}()
		for {
			b, _, err := c.Read()
			if err != nil {
				return
			}
			n.passed.Add(int64(len(b)))
		}
	}()
	return func() { cancel(); hc.CloseIdleConnections(); wg.Wait() }
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

// rogueServer has the node of the owner a, which ignores all limits, with
// tunnels to each of the gateways, and a sandbox on it.
func rogueServer(t *testing.T, gateways int) (n *rogue, all []*testServer, urls []string, id string) {
	t.Helper()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	quick := func(c *Config) { c.OwnerCheck, c.JoinToken = 20*time.Millisecond, "join" }
	for i := range gateways {
		if gateways == 1 {
			all = append(all, newTestServer(t, st, quick))
		} else {
			all = append(all, newReplica(t, st, fmt.Sprint("r", i), quick))
		}
		urls = append(urls, serveNode(t, all[i].Handler()))
	}
	s := all[0]
	s.addAdmin()
	s.setOwner("a", `{"limits":{"max_requests":100}}`)
	n = &rogue{machine: &machine{snapNode: &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}, lies: true, guards: map[string]proto.NodeGuard{}}}
	tok := s.joinOwn("a", "mine")
	for _, url := range urls {
		tunnelNode(t, url, "mine", tok, 30, n)
	}
	return n, all, urls, s.make("a", `{}`)
}

// A node of a customer that ignores the limits can't get more through the
// gateways than own_nodes_rate, whatever carries it, which way, and through how
// many gateways.
func TestOwnNodesRateHoldsAgainstTheNode(t *testing.T) {
	for _, gateways := range []int{1, 2} {
		t.Run(fmt.Sprint(gateways), func(t *testing.T) {
			n, all, urls, id := rogueServer(t, gateways)
			n.floods.Store(true)

			// Without the limit it is much faster: the test would see it.
			during := func(d time.Duration) (bytes int64, took time.Duration) {
				began, before := time.Now(), n.passed.Load()
				time.Sleep(d)
				bytes = n.passed.Load() - before
				return bytes, time.Since(began)
			}
			const rate, burst = 4_000_000, 3_000_000
			var stops []func()
			for i, url := range urls {
				stops = append(stops, n.use(t, url, all[i].keys["a"], id))
			}
			eventually(t, "it sends", func() bool { return n.passed.Load() > 10<<20 })
			if got, took := during(300 * time.Millisecond); float64(got) < 5*rate*took.Seconds() {
				t.Skipf("only %d bytes in %v without a limit: this machine is too busy", got, took)
			}

			// It holds for what is open already.
			set := func(limits string) { all[0].setOwner("a", `{"limits":{"max_requests":100`+limits+`}}`) }
			set(fmt.Sprintf(`,"own_nodes_rate":{"bytes_per_sec":%d,"burst_bytes":%d}`, rate, burst))
			for _, s := range all {
				eventually(t, "every gateway knows", func() bool {
					s.traffic.mu.Lock()
					defer s.traffic.mu.Unlock()
					return s.traffic.of["a"] != nil && s.traffic.of["a"].limited.Load()
				})
			}
			// What was let through before is still on its way: in buffers.
			settled := func() int64 { got, _ := during(100 * time.Millisecond); return got }
			eventually(t, "the burst is used up", func() bool { return settled() < rate/10*3/2 })
			got, took := during(2 * time.Second)
			if most := rate*took.Seconds() + 4*slotTime.Seconds()*rate; float64(got) > most {
				t.Errorf("%d bytes in %v, at most %.0f", got, took, most)
			}
			if least := rate * took.Seconds() * 0.75; float64(got) < least {
				t.Errorf("%d bytes in %v, at least %.0f: more is held back than has to be", got, took, least)
			}

			// From a rest: the burst and then the rate, and not a byte more.
			for _, stop := range stops {
				stop()
			}
			time.Sleep(time.Second)
			began, before := time.Now(), n.passed.Load()
			for i, url := range urls {
				stops[i] = n.use(t, url, all[i].keys["a"], id)
			}
			time.Sleep(1500 * time.Millisecond)
			got, took = n.passed.Load()-before, time.Since(began)
			if most := burst + rate*took.Seconds(); float64(got) > most {
				t.Errorf("%d bytes in %v from a rest, at most %.0f", got, took, most)
			}
			// Without it again at once.
			set(``)
			eventually(t, "it is fast again", func() bool { got, _ := during(100 * time.Millisecond); return got > rate })
			for _, stop := range stops {
				stop()
			}
		})
	}
}

// The nodes of the server and the other owners don't notice.
func TestOwnNodesRateIsForThoseNodesOnly(t *testing.T) {
	n, all, _, _ := rogueServer(t, 1)
	s := all[0]
	tok := s.register("n1", "")
	tunnelNode(t, serveNode(t, s.Handler()), "n1", tok, 2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	s.setOwner("a", `{"limits":{"own_nodes_rate":{"bytes_per_sec":1024,"burst_bytes":0}}}`)
	s.setOwner("b", `{"limits":{"own_nodes_rate":{"bytes_per_sec":1024,"burst_bytes":0}}}`)
	s.addSandbox("sb1", "a")
	s.want(200, "a", "GET", "/v1/sandboxes/sb1/files?path=x", "")
	s.traffic.mu.Lock()
	defer s.traffic.mu.Unlock()
	if len(s.traffic.of) != 1 || s.traffic.of["a"] == nil {
		t.Errorf("%v", s.traffic.of)
	}
	_ = n
}

// bucketStore counts what is taken and can fail.
type bucketStore struct {
	store.OwnerStore
	takes atomic.Int64
	fails atomic.Bool
}

func (b *bucketStore) TakeTraffic(ctx context.Context, owner string, n int64, r proto.EgressRate, now time.Time) (int64, error) {
	b.takes.Add(1)
	if b.fails.Load() {
		return 0, errors.New("the database is away")
	}
	return b.OwnerStore.TakeTraffic(ctx, owner, n, r, now)
}

func testTraffic(t testing.TB, r proto.EgressRate) (*traffic, *ownerTraffic, *bucketStore) {
	t.Helper()
	st := &bucketStore{OwnerStore: store.NewMemory()}
	tr := &traffic{base: t.Context, st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rateOf(t, st, r)
	o, err := tr.join(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return tr, o, st
}

func rateOf(t testing.TB, st store.OwnerStore, r proto.EgressRate) {
	t.Helper()
	l := store.OwnerLimits{OwnNodesRate: &r}
	if r == (proto.EgressRate{}) {
		l.OwnNodesRate = nil
	}
	if _, err := st.SetOwner(t.Context(), "a", store.OwnerChange{Limits: &l}); err != nil {
		t.Fatal(err)
	}
}

// While the store doesn't answer, each gateway goes on with its share, and what
// passed then counts once it does.
func TestTrafficWithoutTheStore(t *testing.T) {
	const rate = 1_000_000
	tr, o, st := testTraffic(t, proto.EgressRate{BytesPerSec: rate, BurstBytes: 5 * rate})
	tr.replicas.Store(2)
	st.fails.Store(true)
	began, passed := time.Now(), 0
	for passed < rate {
		if !o.pay(o.most(4096), t.Context().Done()) {
			t.Fatal("refused")
		}
		passed += o.most(4096)
	}
	// Half the rate, and up to a second of it before.
	if took := time.Since(began); took < 800*time.Millisecond || took > 4*time.Second {
		t.Errorf("%d bytes took %v", passed, took)
	}
	st.fails.Store(false)
	eventually(t, "the store knows of them", func() bool {
		o.pay(1, t.Context().Done())
		left, err := st.OwnerStore.TakeTraffic(t.Context(), "a", 0, proto.EgressRate{BytesPerSec: 1024, BurstBytes: 5 * rate}, time.Now().Add(-time.Hour))
		return err == nil && left < 5*rate-int64(passed)*9/10
	})
}

func TestTrafficBucket(t *testing.T) {
	const rate = 1_000_000
	tr, o, st := testTraffic(t, proto.EgressRate{BytesPerSec: rate, BurstBytes: rate})
	left := func() int64 {
		n, err := st.OwnerStore.TakeTraffic(t.Context(), "a", 0, proto.EgressRate{BytesPerSec: rate, BurstBytes: rate}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	forever := t.Context().Done()

	// Many small ones cost the store next to nothing, and what isn't used goes back.
	for range 1000 {
		o.pay(100, forever)
	}
	if n := st.takes.Load(); n > 10 {
		t.Errorf("1000 requests asked the store %d times", n)
	}
	eventually(t, "the rest is back", func() bool { return left() == rate })

	// Everybody gets a turn: a terminal waits no longer than a slot, however much
	// is being downloaded.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o.pay(o.most(1<<20), stop) {
				select {
				case <-stop: // without a limit nothing waits
					return
				case <-time.After(time.Microsecond):
				}
			}
		}()
	}
	eventually(t, "the bucket is empty", func() bool { return left() < 0 })
	var worst time.Duration
	for range 20 {
		began := time.Now()
		o.pay(50, forever)
		worst = max(worst, time.Since(began))
		time.Sleep(5 * time.Millisecond)
	}
	if worst > time.Second {
		t.Errorf("a key waited for %v", worst)
	}

	// Another rate, and none, hold for those who wait.
	rateOf(t, st, proto.EgressRate{BytesPerSec: 1024})
	if err := tr.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits := make(chan bool, 1)
	go func() { waits <- o.pay(512*20, forever) }()
	select {
	case <-waits:
		t.Error("10 KiB at 1 KiB a second took no time")
	case <-time.After(300 * time.Millisecond):
	}
	rateOf(t, st, proto.EgressRate{})
	if err := tr.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-waits:
		if !ok {
			t.Error("refused")
		}
	case <-time.After(5 * time.Second):
		t.Error("it still waits without a limit")
	}
	close(stop)
	wg.Wait()

	// A connection that is closed waits no more, and takes nothing.
	rateOf(t, st, proto.EgressRate{BytesPerSec: 1024})
	if err := tr.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	defer b.Close()
	c := o.paid(a)
	done := make(chan error, 1)
	go func() { _, err := c.Write(make([]byte, 1<<20)); done <- err }()
	go io.Copy(io.Discard, b)
	time.Sleep(50 * time.Millisecond)
	c.Close()
	c.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a megabyte at 1 KiB a second")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a closed connection still waits")
	}
	tr.leave(o)
	if len(tr.of) != 0 {
		t.Errorf("%v is left", tr.of)
	}
}

// BenchmarkOwnNodesRate is what the limit costs a small request on a tunnel that
// is open, over loopback. full is an owner who sends all it may, from 32
// connections: takes/s is how often the store is asked then.
func BenchmarkOwnNodesRate(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer srv.Close()
	for _, v := range []struct {
		name string
		rate proto.EgressRate
	}{{"not counted", proto.EgressRate{}}, {"no limit", proto.EgressRate{}}, {"limit", proto.EgressRate{BytesPerSec: 1e9, BurstBytes: 1 << 40}}} {
		b.Run(v.name, func(b *testing.B) {
			tr, o, st := testTraffic(b, v.rate)
			hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := net.Dial(network, addr)
				if err != nil || v.name == "not counted" {
					return c, err
				}
				if _, err := tr.join(ctx, "a"); err != nil {
					return nil, err
				}
				return o.paid(c), nil
			}}}
			defer hc.CloseIdleConnections()
			b.ReportAllocs()
			for b.Loop() {
				resp, err := hc.Get(srv.URL)
				if err != nil {
					b.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			b.ReportMetric(float64(st.takes.Load())/float64(b.N), "takes/op")
		})
	}
	b.Run("full", func(b *testing.B) {
		_, o, st := testTraffic(b, proto.EgressRate{BytesPerSec: 25_000_000})
		b.SetParallelism(32)
		b.SetBytes(int64(o.most(1 << 20)))
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				o.pay(o.most(1<<20), b.Context().Done())
			}
		})
		b.ReportMetric(float64(st.takes.Load())/b.Elapsed().Seconds(), "takes/s")
	})
}

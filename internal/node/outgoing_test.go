package node

import (
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const mib = 1 << 20

func bucketAt(now *time.Time, rate, burst int64) *outgoing {
	o := newOutgoing()
	o.now = func() time.Time { return *now }
	o.set(&proto.EgressRate{BytesPerSec: rate, BurstBytes: burst})
	return o
}

// reads has one connection read as much as it may for that long, with the time
// that it waits passing at once, and returns how much that was.
func reads(o *outgoing, now *time.Time, d time.Duration) (total int64) {
	for end := now.Add(d); ; {
		c, wait := o.claim(32 << 10)
		if now.Add(wait).After(end) {
			o.giveBack(c)
			*now = end
			return total
		}
		*now = now.Add(wait)
		o.settle(c, c.n)
		total += int64(c.n)
	}
}

// The Free plan of the contract: 512 MiB at once, and then 6.25 MB a second.
func TestOutgoingBucket(t *testing.T) {
	now := time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)
	const rate, burst = 6250000, 512 * mib
	o := bucketAt(&now, rate, burst)
	near := func(what string, got, want int64) {
		t.Helper()
		if math.Abs(float64(got-want)) > 40<<10 {
			t.Errorf("%s: %d bytes, want %d", what, got, want)
		}
	}
	near("at once", reads(o, &now, 0), burst)
	near("in an hour after that", reads(o, &now, time.Hour), 3600*rate)
	now = now.Add(10 * time.Second) // nothing leaves
	near("after 10 s", reads(o, &now, 0), 10*rate)
	now = now.Add(24 * time.Hour)
	near("after a day", reads(o, &now, 0), burst)
	near("in all", o.total.Load(), 2*burst+3610*rate)

	// The next process has what is left, and what came back in between.
	s := o.saved()
	next := bucketAt(&now, rate, burst)
	now = now.Add(20 * time.Second)
	next.take(s)
	near("after a restart of 20 s", reads(next, &now, 0), 20*rate)

	// The same again changes nothing, a smaller bucket has no more than fits.
	next.set(&proto.EgressRate{BytesPerSec: rate, BurstBytes: burst})
	near("told again", reads(next, &now, 0), 0)
	now = now.Add(time.Hour)
	next.set(&proto.EgressRate{BytesPerSec: rate, BurstBytes: mib})
	near("a smaller bucket", reads(next, &now, 0), mib)
	next.set(nil)
	if c, wait := next.claim(burst); wait != 0 || c.n != burst || next.saved() != nil {
		t.Errorf("without a limit: %+v after %s", c, wait)
	}
}

// Reads that wait for something to come have what they took back when it is less,
// also when the limit changed since then.
func TestOutgoingClaims(t *testing.T) {
	now := time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)
	o := bucketAt(&now, 1000000, 100000)
	left := func(want float64) {
		t.Helper()
		if o.left != want {
			t.Errorf("%v left, want %v", o.left, want)
		}
	}
	idle, _ := o.claim(32 << 10)
	left(100000 - 32<<10)
	o.settle(idle, 1000)
	left(99000)
	all, wait := o.claim(99000)
	if all.n != 99000 || wait != 0 {
		t.Errorf("%+v after %s", all, wait)
	}
	first, w1 := o.claim(32 << 10)
	second, w2 := o.claim(32 << 10)
	if first.n != 1000 || second.n != 1000 || w1 != time.Millisecond || w2 != 2*time.Millisecond {
		t.Errorf("%+v after %s, %+v after %s", first, w1, second, w2)
	}
	o.giveBack(first)
	o.set(&proto.EgressRate{BytesPerSec: 1000000, BurstBytes: 50000})
	o.giveBack(second) // of the one before
	left(-1000)
	o.set(nil)
	unlimited, _ := o.claim(500)
	o.set(&proto.EgressRate{BytesPerSec: 1000000, BurstBytes: 50000})
	o.settle(unlimited, 500)
	left(49500)
}

func pipe(t *testing.T, o *outgoing) (*outConn, net.Conn) {
	near, far := net.Pipe()
	t.Cleanup(func() { near.Close(); far.Close() })
	c := o.conn(near)
	c.leaves.Store(true)
	return c, far
}

// A read that waits for its turn ends as any other does, and loses nothing.
func TestOutgoingReadEnds(t *testing.T) {
	broke := func() *outgoing {
		o := newOutgoing()
		o.set(&proto.EgressRate{BytesPerSec: 1024, BurstBytes: 0})
		for range 200 { // more than a minute
			o.claim(1 << 20)
		}
		return o
	}
	for what, f := range map[string]struct {
		end  func(c *outConn)
		want error
	}{
		"a deadline that passed":  {func(c *outConn) { c.SetReadDeadline(time.Unix(1, 0)) }, os.ErrDeadlineExceeded},
		"a deadline":              {func(c *outConn) { c.SetDeadline(time.Now().Add(20 * time.Millisecond)) }, os.ErrDeadlineExceeded},
		"its end":                 {func(c *outConn) { c.Close() }, net.ErrClosed},
		"no limit any more":       {func(c *outConn) { c.out.set(nil) }, nil},
		"another, larger, bucket": {func(c *outConn) { c.out.set(nil); c.out.set(&proto.EgressRate{BytesPerSec: mib, BurstBytes: mib}) }, nil},
	} {
		t.Run(what, func(t *testing.T) {
			c, far := pipe(t, broke())
			go far.Write([]byte("hello"))
			type result struct {
				n   int
				err error
			}
			got := make(chan result, 1)
			go func() { n, err := c.Read(make([]byte, 100)); got <- result{n, err} }()
			select {
			case r := <-got:
				t.Fatalf("it didn't wait: %+v", r)
			case <-time.After(20 * time.Millisecond):
			}
			f.end(c)
			select {
			case r := <-got:
				if !errors.Is(r.err, f.want) || f.want == nil && r.n != 5 || f.want != nil && r.n != 0 {
					t.Errorf("%+v, want %v", r, f.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("it still waits")
			}
		})
	}
}

// Whatever way it takes, all that leaves a sandbox goes through one bucket.
// What comes in, and what the node asks for itself, doesn't.
func TestOutgoingWays(t *testing.T) {
	const rate, burst = 4 * mib, 2 * mib
	big := strings.Repeat("x", 3*mib)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, big)
			return
		}
		io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	n, rt := newHookNode(t, Config{EgressHostAccess: true})
	rt.wrap = func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/big":
				io.WriteString(w, big)
			case "/quiet":
				io.Copy(io.Discard, r.Body)
			default:
				h.ServeHTTP(w, r)
			}
		})
	}
	no := false
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Egress: &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: &no}}); err != nil {
		t.Fatal(err)
	}
	e, _ := n.get("sb1")
	rt.dial = rt.guests["sb1"].dial // for any port
	h := httptest.NewServer(n.Handler())
	defer h.Close()
	inet := unixProxyClient(t, filepath.Join(rt.dir, "sb1.sock"))
	ask := func(c *http.Client, method, url, body string) {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		resp, err := c.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != 200 {
			t.Errorf("%s %s: %d %v", method, url, resp.StatusCode, err)
		}
	}
	base := h.URL + "/internal/v1/sandboxes/sb1/"
	ways := map[string]func(){
		"upload":  func() { ask(inet, "POST", up.URL, big) },
		"guest":   func() { ask(http.DefaultClient, "GET", base+"guest/big", "") },
		"preview": func() { ask(http.DefaultClient, "GET", base+"preview/80/big", "") },
	}
	free := map[string]func(){
		"download": func() { ask(inet, "GET", up.URL, "") },
		"input":    func() { ask(http.DefaultClient, "POST", base+"guest/quiet", big) },
		"the node": func() {
			resp, err := e.guestCli.HTTP.Get("http://guest/big")
			if err != nil {
				t.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		},
	}
	refill := func() { // a full bucket
		e.out.set(nil)
		e.out.set(&proto.EgressRate{BytesPerSec: rate, BurstBytes: burst})
	}
	counted := func(f func()) (int64, time.Duration) {
		began, had := time.Now(), e.out.total.Load()
		f()
		return e.out.total.Load() - had, time.Since(began)
	}
	for what, f := range ways {
		refill()
		if got, took := counted(f); got < 3*mib || got > 3*mib+100<<10 || took < 230*time.Millisecond || took > 5*time.Second {
			t.Errorf("%s: %d bytes in %s, want 3 MiB in 250 ms", what, got, took)
		}
	}
	for what, f := range free {
		refill()
		if got, _ := counted(f); got > 10<<10 {
			t.Errorf("%s: %d bytes left the sandbox", what, got)
		}
	}
	refill()
	got, took := counted(func() {
		var wg sync.WaitGroup
		for _, f := range ways {
			wg.Add(1)
			go func() { defer wg.Done(); f() }()
		}
		wg.Wait()
	})
	if got < 9*mib || took < 1700*time.Millisecond || took > 10*time.Second {
		t.Errorf("all together: %d bytes in %s, want 9 MiB in 1.75 s", got, took)
	}
	if v, _ := n.Get("sb1"); v.EgressBytesOut < 18*mib {
		t.Errorf("the node says that %d bytes left it", v.EgressBytesOut)
	}
}

// The next process of the node goes on with what the bucket had, not with a new
// one.
func TestOutgoingAfterARestart(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	mustCreate(t, n.Node, "sb1")
	mustGuard(t, n.Node, "sb1", proto.NodeGuard{Egress: &proto.EgressRate{BytesPerSec: 1024, BurstBytes: 100 * mib}})
	e, _ := n.get("sb1")
	c, _ := e.out.claim(90 * mib)
	e.out.settle(c, c.n)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = startKept(t, d, m)
	e, ok := n.get("sb1")
	if !ok || e.out.rate == nil || e.out.left < 9*mib || e.out.left > 11*mib {
		t.Fatalf("%v: %+v, want what was left", ok, e)
	}
}

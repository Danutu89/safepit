package node

import (
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// All that leaves a sandbox comes to the node through a connection that it
// reads: one that the guest opened to its egress proxy, or one that the node
// opened to the guest for somebody outside (exec, files, terminals, tunnels,
// previews). outConn counts what is read there, and holds it to the rate of the
// owner (proto.EgressRate) by reading more slowly, so the guest has to wait. What
// goes in is only written, and never waits.
//
// What the node asks the guest for itself (entry.guestCli) doesn't count. It
// goes over the same connections, one request at a time.

// outTurn is how long the largest read takes at the rate, so that many
// connections that send at once don't keep a terminal waiting for long: a
// thousand of them take turns within a second.
const outTurn = time.Millisecond

// outgoing is what left one sandbox, and its bucket.
type outgoing struct {
	total   atomic.Int64
	limited atomic.Bool

	mu   sync.Mutex
	rate *proto.EgressRate
	left float64 // less than nothing: what reads still wait for
	at   time.Time
	gen  int           // goes up with rate
	news chan struct{} // closed when rate changes
	now  func() time.Time
}

func newOutgoing() *outgoing { return &outgoing{news: make(chan struct{}), now: time.Now} }

type savedOutgoing struct {
	Left int64 `json:"left"`
	At   int64 `json:"at"`
}

// set has r hold from now on, with a full bucket if there was none.
func (o *outgoing) set(r *proto.EgressRate) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if same(o.rate, r) {
		return
	}
	o.fill()
	was := o.rate
	o.rate, o.at = r, o.now()
	switch {
	case r == nil:
		o.left = 0
	case was == nil:
		o.left = float64(r.BurstBytes)
	default:
		o.left = min(o.left, float64(r.BurstBytes))
	}
	o.limited.Store(r != nil)
	o.gen++
	close(o.news)
	o.news = make(chan struct{})
}

func (o *outgoing) saved() *savedOutgoing {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rate == nil {
		return nil
	}
	o.fill()
	return &savedOutgoing{int64(o.left), o.at.UnixNano()}
}

// take has the bucket go on from s, which can be nil, after set.
func (o *outgoing) take(s *savedOutgoing) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if s == nil || o.rate == nil {
		return
	}
	o.left, o.at = float64(s.Left), time.Unix(0, s.At)
	o.fill()
}

// fill adds what came back since the last time. Caller holds o.mu.
func (o *outgoing) fill() {
	if o.rate == nil {
		return
	}
	now := o.now()
	if d := now.Sub(o.at); d > 0 {
		o.left = min(o.left+d.Seconds()*float64(o.rate.BytesPerSec), float64(o.rate.BurstBytes))
	}
	o.at = now
}

// claim is what a read took from the bucket before it had anything.
type claim struct {
	n, gen int
	news   chan struct{} // of when it was made
}

// claim takes up to want bytes from the bucket. The read has to wait first.
func (o *outgoing) claim(want int) (claim, time.Duration) {
	if !o.limited.Load() || want == 0 {
		return claim{n: want, gen: -1}, 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rate == nil {
		return claim{n: want, gen: -1}, 0
	}
	o.fill()
	if float64(want) > o.left {
		want = min(want, max(512, int(o.rate.BytesPerSec*int64(outTurn)/int64(time.Second))))
	}
	o.left -= float64(want)
	c := claim{want, o.gen, o.news}
	if o.left >= 0 {
		return c, 0
	}
	return c, time.Duration(-o.left / float64(o.rate.BytesPerSec) * float64(time.Second))
}

// settle is for a read that got n bytes with c, which left the sandbox.
func (o *outgoing) settle(c claim, n int) {
	o.total.Add(int64(n))
	o.correct(c, n)
}

func (o *outgoing) giveBack(c claim) {
	if c.gen >= 0 {
		o.correct(c, 0)
	}
}

// correct has the bucket without n bytes, instead of those of c.
func (o *outgoing) correct(c claim, n int) {
	if c.gen < 0 && !o.limited.Load() {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rate == nil {
		return
	}
	back := -n
	if c.gen == o.gen {
		back += c.n
	}
	o.left = min(o.left+float64(back), float64(o.rate.BurstBytes))
}

// ---- connections ----

// outConn is a connection to a guest, of which each read counts while leaves is
// true.
type outConn struct {
	net.Conn
	out    *outgoing
	leaves atomic.Bool

	mu       sync.Mutex
	deadline time.Time
	moved    chan struct{} // closed when deadline changes
	closed   chan struct{}
	once     sync.Once
}

func (o *outgoing) conn(c net.Conn) *outConn {
	return &outConn{Conn: c, out: o, moved: make(chan struct{}), closed: make(chan struct{})}
}

// dialed is for what a runtime's Dial returned.
func (o *outgoing) dialed(c net.Conn, err error) (net.Conn, error) {
	if err != nil {
		return nil, err
	}
	return o.conn(c), nil
}

// leaves is r, a request to the guest, whose answer counts or not.
func leaves(r *http.Request, yes bool) *http.Request {
	return r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		if c, ok := i.Conn.(*outConn); ok {
			c.leaves.Store(yes)
		}
	}}))
}

// staysHere is for what the node asks for itself.
type staysHere struct{ http.RoundTripper }

func (t staysHere) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.RoundTripper.RoundTrip(leaves(r, false))
}

func (c *outConn) NetConn() net.Conn { return c.Conn }

// Read waits before it reads, not after: a read that a deadline ends must not
// have taken anything. The one that waits for the answer on an idle connection
// began before anybody knew whether that counts.
func (c *outConn) Read(p []byte) (int, error) {
	for {
		turn, wait := claim{n: len(p), gen: -1}, time.Duration(0)
		if c.leaves.Load() {
			turn, wait = c.out.claim(len(p))
		}
		if wait > 0 {
			again, err := c.wait(turn, wait)
			if again || err != nil {
				c.out.giveBack(turn)
				if err != nil {
					return 0, err
				}
				continue
			}
		}
		n, err := c.Conn.Read(p[:turn.n])
		if c.leaves.Load() {
			c.out.settle(turn, n)
		} else {
			c.out.giveBack(turn)
		}
		return n, err
	}
}

// wait reports whether the rate changed in the meantime.
func (c *outConn) wait(turn claim, d time.Duration) (again bool, err error) {
	due := time.NewTimer(d)
	defer due.Stop()
	for {
		c.mu.Lock()
		deadline, moved := c.deadline, c.moved
		c.mu.Unlock()
		var late <-chan time.Time
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				return false, os.ErrDeadlineExceeded
			}
			t := time.NewTimer(left)
			defer t.Stop()
			late = t.C
		}
		select {
		case <-due.C:
			return false, nil
		case <-turn.news:
			return true, nil
		case <-c.closed:
			return false, net.ErrClosed
		case <-late:
			return false, os.ErrDeadlineExceeded
		case <-moved:
		}
	}
}

func (c *outConn) SetDeadline(t time.Time) error {
	c.moveDeadline(t)
	return c.Conn.SetDeadline(t)
}

func (c *outConn) SetReadDeadline(t time.Time) error {
	c.moveDeadline(t)
	return c.Conn.SetReadDeadline(t)
}

func (c *outConn) moveDeadline(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
	close(c.moved)
	c.moved = make(chan struct{})
}

func (c *outConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *outConn) CloseWrite() error { return closeWrite(c.Conn) }

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return net.ErrClosed // ends both directions
}

// outListener is the listener of an egress proxy.
type outListener struct {
	net.Listener
	out *outgoing
}

func (l outListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	oc := l.out.conn(c)
	oc.leaves.Store(true)
	return oc, nil
}

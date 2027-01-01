package gateway

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The traffic between the gateways and the nodes of an owner, held to the
// own_nodes_rate of the owner (docs/design/OWN-NODES-RATE.md). Such a node may
// ignore every limit that it is told, but it is only reached through the tunnels
// that it opened. All that goes through one, both ways, is counted at the
// gateway that has it: once, also when another replica sent the request there.
//
// The bucket is in the store, one for all replicas. A gateway takes a part of it
// at a time, a slot, and hands that out to its connections in turn. So the store
// is asked a few times a second for an owner that sends a lot, whatever the
// number of requests, and never for one without a limit.
const (
	// slotTime is how long a slot lasts at the rate. While the bucket is empty
	// the replicas take turns, so it is also how long one waits for another.
	slotTime = 200 * time.Millisecond
	// slotMin and slotMax bound it. At full speed each is twice the one before.
	slotMin = 512
	slotMax = 16 << 20
	// slotStep is how often a part of a slot is handed out.
	slotStep = 5 * time.Millisecond
	// turnTime is how long one read or write takes at the rate, so that a terminal
	// gets its turn beside many downloads.
	turnTime = time.Millisecond
	turnMin  = 512
	turnMax  = 64 << 10
	// trafficIdle is when a gateway gives back what it has left.
	trafficIdle = 3 * time.Second
	// trafficStore is how long the store may take. Without an answer the gateway
	// goes on with its share of the rate.
	trafficStore = time.Second
)

type traffic struct {
	base func() context.Context
	st   store.OwnerStore
	log  *slog.Logger
	// replicas is how many gateways there were at the last look.
	replicas atomic.Int32

	mu sync.Mutex
	of map[string]*ownerTraffic
}

// ownerTraffic is what this gateway has of the bucket of one owner.
type ownerTraffic struct {
	t       *traffic
	id      string
	limited atomic.Bool
	turn    atomic.Int64

	users int // under traffic.mu

	mu      sync.Mutex
	rate    *proto.EgressRate
	have    int64 // handed to this gateway, and not used
	low     int64 // with less than this, the next slot is due
	queue   []*payer
	running bool
	kick    chan struct{} // for run: somebody waits, or have is low
	news    chan struct{} // closed when rate changes
}

type payer struct {
	n    int64
	paid chan struct{}
}

// join returns the traffic of owner for one more connection. leave ends it.
func (t *traffic) join(ctx context.Context, owner string) (*ownerTraffic, error) {
	t.mu.Lock()
	o := t.of[owner]
	if o != nil {
		o.users++
	}
	t.mu.Unlock()
	if o != nil {
		return o, nil
	}
	// The limit first: a node that comes back again and again sends nothing
	// without one.
	rates, err := t.st.TrafficRates(ctx, []string{owner})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if o = t.of[owner]; o == nil {
		o = &ownerTraffic{t: t, id: owner, kick: make(chan struct{}, 1), news: make(chan struct{})}
		if t.of == nil {
			t.of = map[string]*ownerTraffic{}
		}
		t.of[owner] = o
		o.set(rates)
	}
	o.users++
	return o, nil
}

func (t *traffic) leave(o *ownerTraffic) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if o.users--; o.users == 0 {
		delete(t.of, o.id)
	}
}

// refresh gives the owners the rates that they have now.
func (t *traffic) refresh(ctx context.Context) error {
	t.mu.Lock()
	ids := make([]string, 0, len(t.of))
	for id := range t.of {
		ids = append(ids, id)
	}
	t.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	rates, err := t.st.TrafficRates(ctx, ids)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range ids {
		if o := t.of[id]; o != nil {
			o.set(rates)
		}
	}
	return nil
}

// trafficLoop keeps the rates up to date for as long as anything is open, also
// in a gateway that drains or that another process has replaced.
func (s *Server) trafficLoop() {
	t := time.NewTicker(2 * s.cfg.OwnerCheck)
	defer t.Stop()
	for {
		select {
		case <-s.baseCtx.Done():
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(s.baseCtx, 5*time.Second)
		if err := s.traffic.refresh(ctx); err != nil && s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "the rates of owners with nodes of their own can't be read, the last ones stay", "err", err)
		}
		if s.ha {
			if live, err := s.replicaStore.ListReplicas(ctx, time.Now().UTC().Add(-replicaTTL)); err == nil {
				s.traffic.replicas.Store(int32(len(live)))
			}
		}
		cancel()
	}
}

func (o *ownerTraffic) set(rates map[string]proto.EgressRate) {
	o.mu.Lock()
	defer o.mu.Unlock()
	r, ok := rates[o.id]
	if ok == (o.rate != nil) && (!ok || r == *o.rate) {
		return
	}
	if o.rate = nil; ok {
		o.rate = &r
		o.turn.Store(min(max(r.BytesPerSec*int64(turnTime)/int64(time.Second), turnMin), turnMax))
	} else {
		o.have, o.low = 0, 0
		for _, p := range o.queue {
			close(p.paid)
		}
		o.queue = nil
	}
	o.limited.Store(ok)
	close(o.news)
	o.news = make(chan struct{})
}

// most is how much of n one read or write may be.
func (o *ownerTraffic) most(n int) int {
	if o.limited.Load() {
		return min(n, int(o.turn.Load()))
	}
	return n
}

// pay returns once n bytes may pass, or false after gone.
func (o *ownerTraffic) pay(n int, gone <-chan struct{}) bool {
	if !o.limited.Load() {
		return true
	}
	o.mu.Lock()
	if o.rate == nil {
		o.mu.Unlock()
		return true
	}
	var p *payer
	if len(o.queue) == 0 && o.have >= int64(n) {
		o.have -= int64(n)
	} else {
		p = &payer{n: int64(n), paid: make(chan struct{})}
		o.queue = append(o.queue, p)
	}
	if p != nil || o.have < o.low {
		o.wantMore()
	}
	o.mu.Unlock()
	if p == nil {
		return true
	}
	select {
	case <-p.paid:
		return true
	case <-gone:
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, q := range o.queue {
		if q == p {
			o.queue = append(o.queue[:i:i], o.queue[i+1:]...)
			o.serve()
			break
		}
	}
	return false
}

// wantMore has run take another slot. Caller holds o.mu.
func (o *ownerTraffic) wantMore() {
	if o.running {
		select {
		case o.kick <- struct{}{}:
		default:
		}
		return
	}
	o.running = true
	go o.run()
}

// serve hands out what there is, in the order they came. Caller holds o.mu.
func (o *ownerTraffic) serve() {
	for len(o.queue) > 0 && o.queue[0].n <= o.have {
		o.have -= o.queue[0].n
		close(o.queue[0].paid)
		o.queue[0] = nil
		o.queue = o.queue[1:]
	}
}

func (o *ownerTraffic) add(n int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rate != nil { // else they all passed
		o.have += n
		o.serve()
	}
}

// slot is a part of the bucket. The bucket gets as many bytes as it has while it
// lasts, from start to end, so they are handed out evenly in that time.
type slot struct {
	n          int64
	start, end time.Time
}

// taking is what run knows of the slots before.
type taking struct {
	owed  int64     // passed without the store, which has to hear of it
	last  time.Time // the end of the last one that the store didn't give
	bad   bool      // the store didn't answer
	again time.Time // when to ask it again
}

// run takes slots for as long as somebody needs them.
func (o *ownerTraffic) run() {
	var k taking
	size, base := int64(0), o.t.base()
	idle := time.NewTimer(trafficIdle)
	defer idle.Stop()
	for {
		o.mu.Lock()
		if o.rate == nil || base.Err() != nil {
			o.running = false
			o.mu.Unlock()
			return
		}
		rate, news := *o.rate, o.news
		if len(o.queue) == 0 && o.have >= o.low {
			o.mu.Unlock()
			idle.Reset(trafficIdle)
			select {
			case <-o.kick:
			case <-news:
			case <-base.Done():
			case <-idle.C:
				if o.rest(rate, k.owed) {
					return
				}
			}
			continue
		}
		o.mu.Unlock()

		least := min(max(int64(float64(rate.BytesPerSec)*slotTime.Seconds()), slotMin), slotMax)
		size = min(max(size, least), slotMax)
		s := o.next(base, rate, size, least, &k)
		atOnce := !s.end.After(time.Now())
		o.mu.Lock()
		if o.low = 0; atOnce {
			o.low = size / 2 // before it is needed: at full speed nobody should wait
		}
		o.mu.Unlock()
		if atOnce {
			o.add(s.n)
			size *= 2
			continue
		}
		size = least
		o.hand(base, s, news)
	}
}

// next takes the next slot, of size or, if the bucket has less, at least least.
func (o *ownerTraffic) next(base context.Context, rate proto.EgressRate, size, least int64, k *taking) slot {
	lasts := func(n int64) time.Duration {
		return time.Duration(float64(n) / float64(rate.BytesPerSec) * float64(time.Second))
	}
	take := func(n int64) (int64, error) {
		ctx, cancel := context.WithTimeout(base, trafficStore)
		defer cancel()
		return o.t.st.TakeTraffic(ctx, o.id, n, rate, time.Now().UTC())
	}
	if !k.bad || !time.Now().Before(k.again) {
		left, err := take(size + k.owed)
		if err == nil {
			if k.bad {
				o.t.log.Info("the traffic of an owner is counted for all gateways again", "owner", o.id)
			}
			k.owed, k.bad = 0, false
			if more := min(-left, size-least); more > 0 {
				// The others would wait for this one until all of it is there.
				if now, err := take(-more); err == nil {
					left, size = now, size-more
				}
			}
			s := slot{n: size, end: time.Now()}
			if left < 0 {
				s.end = s.end.Add(lasts(-left))
			}
			s.start = s.end.Add(-lasts(size))
			return s
		}
		if !k.bad && base.Err() == nil {
			o.t.log.Warn("the traffic of an owner can't be counted for all gateways: this one goes on with its share of the rate", "owner", o.id, "err", err)
		}
		k.bad, k.again = true, time.Now().Add(trafficStore)
	}
	// As much as each of them gets when all send, and none of the burst. The time
	// that the store took counts.
	n := max(least/int64(max(o.t.replicas.Load(), 1)), 1)
	if since := time.Now().Add(-trafficStore); k.last.Before(since) {
		k.last = since
	}
	s := slot{n: n, start: k.last, end: k.last.Add(lasts(least))}
	k.last, k.owed = s.end, k.owed+n
	return s
}

// hand gives out s while it lasts. After another rate the rest of it is lost.
func (o *ownerTraffic) hand(base context.Context, s slot, news <-chan struct{}) {
	t := time.NewTicker(slotStep)
	defer t.Stop()
	for given := int64(0); given < s.n; {
		due := s.n
		if now := time.Now(); now.Before(s.end) {
			due = int64(float64(s.n) * max(now.Sub(s.start).Seconds(), 0) / s.end.Sub(s.start).Seconds())
		}
		if due > given {
			o.add(due - given)
			if given = due; given == s.n {
				return
			}
		}
		select {
		case <-t.C:
		case <-news:
			return
		case <-base.Done():
			return
		}
	}
}

// rest gives the store back what is left, and reports whether run can end.
func (o *ownerTraffic) rest(rate proto.EgressRate, owed int64) bool {
	o.mu.Lock()
	if len(o.queue) > 0 || o.rate == nil || *o.rate != rate {
		o.mu.Unlock()
		return false
	}
	back := o.have - owed
	o.have, o.low, o.running = 0, 0, false
	o.mu.Unlock()
	if back == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(o.t.base(), trafficStore)
	defer cancel()
	if _, err := o.t.st.TakeTraffic(ctx, o.id, -back, rate, time.Now().UTC()); err != nil && o.t.base().Err() == nil {
		o.t.log.Warn("traffic that was not used is not given back", "owner", o.id, "bytes", back, "err", err)
	}
	return true
}

// ---- connections ----

// paidConn is a tunnel to a node of an owner.
type paidConn struct {
	net.Conn
	o    *ownerTraffic
	gone chan struct{}
	once sync.Once
}

// paid has all that goes through c count for the owner of o, which it leaves
// when it is closed. The caller is one of its users.
func (o *ownerTraffic) paid(c net.Conn) net.Conn {
	o.t.mu.Lock()
	o.users++
	o.t.mu.Unlock()
	return &paidConn{Conn: c, o: o, gone: make(chan struct{})}
}

// Read waits after it has read, before anybody gets the bytes. A connection that
// waits for something to read has taken nothing from the others, and one read by
// another connection each time is no way around the limit. The node soon has to
// wait as well: the kernel holds only so much.
func (c *paidConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p[:c.o.most(len(p))])
	if n > 0 && !c.o.pay(n, c.gone) {
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *paidConn) Write(p []byte) (done int, err error) {
	for {
		n := c.o.most(len(p) - done)
		if n > 0 && !c.o.pay(n, c.gone) {
			return done, net.ErrClosed
		}
		w, err := c.Conn.Write(p[done : done+n])
		if done += w; err != nil || done == len(p) {
			return done, err
		}
	}
}

func (c *paidConn) Close() error {
	c.once.Do(func() {
		close(c.gone)
		c.o.t.leave(c.o)
	})
	return c.Conn.Close()
}

// NetConn is for tcpalive and tunnelEnded.
func (c *paidConn) NetConn() net.Conn { return c.Conn }

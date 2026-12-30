package node

import (
	"context"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

// A gateway without replicas knows its nodes only in memory. After a restart it
// refuses their tunnels until they register again, so the first tunnel that is
// refused has the heartbeat sent, which does that, instead of waiting for its
// turn.

// rejoinSpread is the time over which the nodes of a gateway that restarted
// register again. Their tunnels are all refused at about the same moment.
const rejoinSpread = time.Second

// rejoin is what the tunnels and the heartbeat of a node tell each other.
type rejoin struct {
	refused chan string // the token with which a tunnel was refused

	mu         sync.Mutex
	registered chan struct{} // closed by the next registration
}

func newRejoin() rejoin {
	return rejoin{refused: make(chan string, 1), registered: make(chan struct{})}
}

// tunnelAnswered takes note of a tunnel that was asked for with tok.
func (r *rejoin) tunnelAnswered(status int, tok string) {
	if status != http.StatusUnauthorized && status != http.StatusNotFound {
		return
	}
	select {
	case r.refused <- tok:
	default: // another one said it
	}
}

// next returns the channel that the next registration closes.
func (r *rejoin) next() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registered
}

func (r *rejoin) done() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.registered)
	r.registered = make(chan struct{})
}

// pause is sleepCtx that ends early with a registration.
func pause(ctx context.Context, d time.Duration, registered <-chan struct{}) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-registered:
	}
}

// earlyBeats is how many heartbeats may be early in a row, for a gateway that
// restarts more than once. In the long run it is one in each interval.
const earlyBeats = 3

// earlyBeat decides which refused tunnel is worth a heartbeat before its time.
// While the heartbeats fail it is one for each token, so that a node that is
// refused for good tries as often as without it. And earlyBeats limits it for a
// gateway that takes the heartbeats and goes on refusing the tunnels.
type earlyBeat struct {
	token string    // "" once a heartbeat or a registration succeeded
	paid  time.Time // each early one moves it on by an interval
	turn  time.Time // when the last early one was due
}

func (e *earlyBeat) wanted(refused, current string, every time.Duration) bool {
	now := time.Now()
	if refused != current || refused == e.token || e.paid.Sub(now) > (earlyBeats-1)*every {
		return false
	}
	if e.paid.Before(now) {
		e.paid = now
	}
	e.token, e.paid = refused, e.paid.Add(every)
	return true
}

// succeeded returns the wait after a heartbeat that the gateway took. After an
// early one the next comes when that was due: otherwise the nodes of a gateway
// that restarted would go on sending theirs together.
func (e *earlyBeat) succeeded(every time.Duration) time.Duration {
	e.token = ""
	if left := time.Until(e.turn); left > 0 {
		return min(left, every)
	}
	return every
}

// spread is a random part of rejoinSpread.
func spread() time.Duration { return rand.N(rejoinSpread) }

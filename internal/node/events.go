package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The node tells the gateway when a sandbox starts, pauses or hibernates, for
// its webhooks: most of that happens without the gateway. Events wait in
// memory, so those that a node has not sent when it stops are lost.

// maxEvents bounds the events that wait while the gateway can't be reached; the
// oldest go first.
const maxEvents = 5000

type events struct {
	mu      sync.Mutex
	waiting []proto.NodeEvent
	dropped int
	more    chan struct{} // wakes eventLoop
}

// tell queues an event of e. Caller holds e.op, so that the events of a sandbox
// keep their order.
func (n *Node) tell(e *entry, typ, reason string) {
	if e.copying {
		return
	}
	var id [12]byte
	rand.Read(id[:])
	ev := proto.NodeEvent{ID: "evt_" + hex.EncodeToString(id[:]), SandboxID: e.id, Type: typ, Reason: reason, At: time.Now().UTC()}
	q := &n.events
	q.mu.Lock()
	q.waiting = append(q.waiting, ev)
	if over := len(q.waiting) - maxEvents; over > 0 {
		q.waiting = q.waiting[over:]
		q.dropped += over
	}
	q.mu.Unlock()
	select {
	case q.more <- struct{}{}:
	default:
	}
}

// next returns the oldest events that wait, without taking them.
func (q *events) next() (evs []proto.NodeEvent, dropped int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	dropped, q.dropped = q.dropped, 0
	return append(evs, q.waiting[:min(len(q.waiting), proto.MaxNodeEvents)]...), dropped
}

// sent takes away the events up to the one with this ID. It may be gone, if
// newer ones needed the room.
func (q *events) sent(last string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, ev := range q.waiting {
		if ev.ID == last {
			q.waiting = q.waiting[i+1:]
			return
		}
	}
}

// eventLoop sends the events to the gateway, in their order.
func (n *Node) eventLoop(ctx context.Context, jc JoinConfig) {
	backoff := reconnectBackoffInitial
	for {
		evs, dropped := n.events.next()
		if dropped > 0 {
			n.log.Warn("the gateway was away for too long: the oldest sandbox events are lost to its webhooks", "events", dropped)
		}
		if len(evs) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-n.events.more:
			}
			continue
		}
		err := postJSON(ctx, jc.client(), jc.GatewayURL+"/internal/v1/nodes/"+n.cfg.ID+"/events", n.currentToken(), proto.NodeEvents{Events: evs}, nil)
		var se *statusErr
		if err == nil || errors.As(err, &se) && (se.code == http.StatusBadRequest ||
			se.code == http.StatusNotFound && strings.Contains(se.msg, "page not found")) { // a gateway that knows no events
			n.events.sent(evs[len(evs)-1].ID)
			backoff = reconnectBackoffInitial
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// A token that is refused is the heartbeat's to renew.
		n.log.Debug("sandbox events not sent, will retry", "err", err)
		sleepCtx(ctx, backoff)
		backoff = nextBackoff(backoff, reconnectBackoffMax)
	}
}

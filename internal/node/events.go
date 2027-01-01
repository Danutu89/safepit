package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The node tells the gateway when a sandbox starts, pauses or hibernates, for
// its webhooks and the events of the admin API: most of that happens without the
// gateway. Events are in a file until they are sent, so a node that starts again
// sends the rest. The file isn't synced: that would make every wake slower, and
// a machine that loses power starts its sandboxes in another state anyway. Then
// the gateway goes by HeartbeatRequest.States.

// maxEvents bounds the events that wait while the gateway can't be reached; the
// oldest go first.
const maxEvents = 5000

// rewriteAfter is how many events that were sent may stay in the file, beside as
// many as wait.
const rewriteAfter = 1000

type events struct {
	mu      sync.Mutex
	waiting []proto.NodeEvent
	dropped int
	more    chan struct{} // wakes eventLoop

	log     *slog.Logger
	path    string // "" without a StateDir: they wait only in memory
	file    *os.File
	written int  // lines in the file, some of them of events that are sent
	failed  bool // the last write, which was logged
}

// open takes back what the node before this one had not sent. It may have sent
// some of it: the gateway knows them by their ID.
func (q *events) open(path string, log *slog.Logger) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.path, q.log = path, log
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Error("what the last run did not tell the gateway about its sandboxes can't be read", "file", path, "err", err)
	}
	for line := range bytes.Lines(b) {
		var ev proto.NodeEvent
		if json.Unmarshal(line, &ev) == nil && ev.ID != "" { // the last one may be cut short
			q.waiting = append(q.waiting, ev)
		}
	}
	if len(q.waiting) > 0 { // else the first event makes the file
		q.waiting = q.waiting[max(0, len(q.waiting)-maxEvents):]
		q.rewrite()
		q.wake()
	}
}

func (q *events) wake() {
	select {
	case q.more <- struct{}{}:
	default:
	}
}

// append writes ev to the file. Caller holds q.mu, as for the rest here.
func (q *events) append(ev proto.NodeEvent) {
	if q.path == "" {
		return
	}
	if q.file == nil { // the first one, or it failed before
		q.rewrite()
		return
	}
	b, err := json.Marshal(ev)
	if err == nil {
		_, err = q.file.Write(append(b, '\n'))
	}
	q.written++
	q.wrote(err)
}

// rewrite makes the file have what waits and nothing else.
func (q *events) rewrite() {
	if q.path == "" {
		return
	}
	q.close()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, ev := range q.waiting {
		enc.Encode(ev) // into memory
	}
	err := os.WriteFile(q.path+".tmp", b.Bytes(), 0o600)
	if err == nil {
		err = os.Rename(q.path+".tmp", q.path)
	}
	if err == nil {
		q.file, err = os.OpenFile(q.path, os.O_WRONLY|os.O_APPEND, 0)
	}
	q.written = len(q.waiting)
	q.wrote(err)
}

func (q *events) wrote(err error) {
	if err != nil {
		q.close()
		if !q.failed {
			q.log.Error("what the sandboxes do can't be written down: the gateway may miss some of it if the node stops now", "file", q.path, "err", err)
		}
	}
	q.failed = err != nil
}

// end leaves the file to the next node.
func (q *events) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.close()
	q.path = ""
}

// again takes the file back after end, with all that is in it.
func (q *events) again(path string) {
	q.mu.Lock()
	q.waiting = nil
	q.mu.Unlock()
	q.open(path, q.log)
}

func (n *Node) eventsPath() string { return filepath.Join(n.cfg.StateDir, "events.jsonl") }

func (q *events) close() {
	if q.file != nil {
		q.file.Close()
		q.file = nil
	}
}

// tell queues an event of e, by who is behind ctx. Caller holds e.op, so that the events of a sandbox
// keep their order.
func (n *Node) tell(ctx context.Context, e *entry, typ, reason string) {
	n.queue(ctx, e, proto.NodeEvent{Type: typ, Reason: reason, At: time.Now().UTC()})
}

// queue is tell for an event with more in it.
func (n *Node) queue(ctx context.Context, e *entry, ev proto.NodeEvent) {
	if e.copying {
		return
	}
	var id [12]byte
	rand.Read(id[:])
	ev.ID, ev.SandboxID, ev.Actor = "evt_"+hex.EncodeToString(id[:]), e.id, actorIn(ctx)
	q := &n.events
	q.mu.Lock()
	q.waiting = append(q.waiting, ev)
	if over := len(q.waiting) - maxEvents; over > 0 {
		q.waiting = q.waiting[over:]
		q.dropped += over
	}
	q.append(ev)
	q.mu.Unlock()
	q.wake()
}

type actorKey struct{}

type byKey struct{}

// withActor notes who is behind a request, for the events of what it does and
// for the exec history. The sandbox doesn't get to know.
func withActor(r *http.Request) *http.Request {
	actor, by := r.Header.Get(proto.HeaderActor), proto.ParseExecBy(r.Header.Get(proto.HeaderBy))
	r.Header.Del(proto.HeaderActor)
	r.Header.Del(proto.HeaderBy)
	ctx := r.Context()
	if actor != "" {
		ctx = context.WithValue(ctx, actorKey{}, actor)
	}
	if by != nil {
		ctx = context.WithValue(ctx, byKey{}, by)
	}
	return r.WithContext(ctx)
}

func byIn(ctx context.Context) *proto.ExecBy {
	by, _ := ctx.Value(byKey{}).(*proto.ExecBy)
	return by
}

func actorIn(ctx context.Context) string {
	a, _ := ctx.Value(actorKey{}).(string)
	return a
}

// states are those of the sandboxes, but for the ones that are changing now,
// or nil while the gateway doesn't have all that was told before.
func (n *Node) states() map[string]string {
	n.mu.Lock()
	es := slices.Collect(maps.Values(n.sbx))
	n.mu.Unlock()
	states := map[string]string{}
	for _, e := range es {
		if e.op.TryLock() { // state and tell go together under it
			if n.moves.of(e.id) == nil {
				states[e.id] = e.state.get()
			}
			e.op.Unlock()
		}
	}
	q := &n.events
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiting) > 0 {
		return nil
	}
	return states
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
			switch {
			case len(q.waiting) == 0 && q.file != nil:
				q.written = 0
				q.wrote(q.file.Truncate(0))
			case q.written > 2*len(q.waiting)+rewriteAfter:
				q.rewrite()
			}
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
			n.log.WarnContext(ctx, "the gateway was away for too long: the oldest sandbox events are lost to its webhooks", "events", dropped)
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
		n.log.DebugContext(ctx, "sandbox events not sent, will retry", "err", err)
		sleepCtx(ctx, backoff)
		backoff = nextBackoff(backoff, reconnectBackoffMax)
	}
}

package node

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/version"
)

// Before its machine reboots, a node puts all of its sandboxes to sleep: they
// wake after it, while one that runs would be lost. The gateway asks for it in
// the answer of a heartbeat, and the next ones say how far it is. Nothing wakes
// meanwhile. That is kept in memory only, so a node that has restarted works as
// before.

var errAllSleep = errors.New("the machine of the sandbox is about to restart, and all sandboxes on it sleep until then: try again in some minutes")

const (
	// Between two rounds over what doesn't sleep yet: twice as long each time.
	sleepAllPause    = 100 * time.Millisecond
	sleepAllMaxPause = 5 * time.Second
	// sleepAllShown bounds NodeSleepAll.Waiting.
	sleepAllShown = 20
)

type sleepAll struct {
	mu   sync.Mutex
	id   string // of the wish; "" = there is none
	err  string // why it isn't followed
	stop context.CancelFunc
}

// on reports whether nothing may run.
func (s *sleepAll) on() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id != "" && s.err == ""
}

// sleepAsked takes what a gateway wants, nil from one that doesn't know.
func (n *Node) sleepAsked(ctx context.Context, id *string) {
	s := &n.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == nil || *id == s.id {
		return
	}
	if s.stop != nil {
		s.stop()
	}
	was := s.id
	s.id, s.err, s.stop = *id, "", nil
	if *id == "" {
		n.log.InfoContext(ctx, "the sandboxes may wake again")
		return
	}
	switch {
	case !n.hibernates() || n.records == nil:
		s.err = "this node keeps its sandboxes in memory only: start it with --hibernate-after"
	case n.records.err != nil:
		s.err = "this node can't read its state directory: see its log"
	}
	defer n.beatNow()
	if s.err != "" {
		n.log.ErrorContext(ctx, "the sandboxes can't be put to sleep", "err", s.err)
		return
	}
	if was == "" {
		n.log.InfoContext(ctx, "all sandboxes are put to sleep, and none may wake until this node has restarted")
	}
	ctx, s.stop = context.WithCancel(ctx)
	go n.sleepNow(ctx)
}

// beatNow has the next heartbeat come at once.
func (n *Node) beatNow() {
	select {
	case n.endedNow <- struct{}{}:
	default:
	}
}

// sleepNow doesn't wait for the ticks of the reaper, which does the work.
func (n *Node) sleepNow(ctx context.Context) {
	for pause := sleepAllPause; ctx.Err() == nil; pause = min(2*pause, sleepAllMaxPause) {
		n.reap(ctx)
		if len(n.awakeNow()) == 0 {
			n.log.InfoContext(ctx, "all sandboxes sleep")
			n.beatNow()
			return // the reaper sees to what was still being made
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// pauseToSleep pauses e, whatever goes on in it: that goes on after its wake.
// The next look at e has it hibernate. Caller holds e.op.
func (n *Node) pauseToSleep(ctx context.Context, e *entry) {
	e.conns.cut()
	n.askOlder(MsgCut, e.id)
	n.trimForPause(ctx, e)
	if err := n.pauseLocked(ctx, e); err != nil {
		n.log.WarnContext(ctx, "a sandbox is not put to sleep, will retry", "sandbox", e.id, "err", err)
		return
	}
	e.setPausedBy(proto.PausedByIdle)
	n.keep(e)
	n.tell(ctx, e, proto.EventSandboxPaused, proto.PausedByIdle)
}

// awakeNow are the sandboxes that a reboot would end.
func (n *Node) awakeNow() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var ids []string
	for id, e := range n.sbx {
		if _, ended := n.ended[id]; ended {
			continue
		}
		switch e.state.get() {
		case proto.StateHibernated, proto.StateError, proto.StateDestroyed:
		default:
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// sleepReport is what the gateway hears of it.
func (n *Node) sleepReport() *proto.NodeSleepAll {
	n.sleep.mu.Lock()
	r := proto.NodeSleepAll{ID: n.sleep.id, Error: n.sleep.err}
	n.sleep.mu.Unlock()
	if r.ID == "" {
		return nil
	}
	left := n.awakeNow()
	r.Left, r.Waiting = len(left), left[:min(len(left), sleepAllShown)]
	return &r
}

// built is the date of this version, for the gateway.
func built() string {
	if t := version.Built(); !t.IsZero() {
		return t.Format(time.RFC3339)
	}
	return ""
}

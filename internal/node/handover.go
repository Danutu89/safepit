package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A node can give its sandboxes to a new process while they work, for an upgrade
// (docs/design/UPGRADES.md). The one that has them settles (Settle), then writes
// down what it knows of them, as when it stops, and sends the rest along: their
// egress listeners and the locks (Switch). The new one is made with Config.From
// and adopts them from the records on disk. Until the old one says so (Moved),
// the new one deletes nothing and starts nothing, so the old one can go on as if
// nothing had been (Unsettle).
//
// Afterwards the old one only has the connections that were open. It tells the
// new one about them, which in turn tells it when a policy changes.

// HandoverState is what the new process has to know and doesn't find on disk.
type HandoverState struct {
	// Sandboxes are those that run or are paused. The new process has to
	// adopt every one of them.
	Sandboxes map[string]HandoverSandbox `json:"sandboxes"`
	// Hibernated are those it has to find on disk.
	Hibernated []string `json:"hibernated,omitempty"`
	// Unusable are those that this process could not use either.
	Unusable []string `json:"unusable,omitempty"`
	// Ended are those that ended by themselves, and why.
	Ended map[string]HandoverEnd `json:"ended,omitempty"`
	// Moves is what isn't on disk of the moves to and from other nodes.
	Moves HandoverMoves `json:"moves,omitzero"`
	// Tokens are those that gateways may still call the node with, and until
	// when (zero: the current one).
	Tokens map[string]time.Time `json:"tokens,omitempty"`
}

// HandoverEnd is why a sandbox ended by itself, and when.
type HandoverEnd struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// HandoverSandbox is what goes with one that runs or is paused.
type HandoverSandbox struct {
	Open       int64               `json:"open,omitempty"` // requests under way
	PausedAt   time.Time           `json:"paused_at,omitzero"`
	BusyAt     int64               `json:"busy_at,omitempty"`
	GuestStale bool                `json:"guest_stale,omitempty"`
	Execs      []string            `json:"execs,omitempty"` // commands that run
	Blocked    []proto.BlockedHost `json:"blocked,omitempty"`
}

// Takeover is what a new process got from the one before it.
type Takeover struct {
	State HandoverState
	// Lock is the one on the records of hibernated sandboxes.
	Lock *os.File
	// Listeners are those of the egress proxies, by sandbox.
	Listeners map[string]net.Listener
	// Outputs are those of the runtime (runtime.Successor), by sandbox.
	Outputs map[string]*os.File
}

// Names of the files that Switch returns.
const (
	fileRecordsLock = "lock:records"
	fileEgress      = "egress:"
	fileOutput      = "output:"
)

// TakeoverFrom puts together what came over the link.
func TakeoverFrom(st HandoverState, m *handover.Message) (t *Takeover, err error) {
	t = &Takeover{State: st, Lock: m.File(fileRecordsLock), Listeners: map[string]net.Listener{}, Outputs: map[string]*os.File{}}
	for id := range st.Sandboxes {
		f := m.File(fileEgress + id)
		if f == nil {
			return nil, fmt.Errorf("node: the egress listener of sandbox %s did not come", id)
		}
		if t.Listeners[id], err = handover.Listener(f); err != nil {
			return nil, err
		}
		t.Outputs[id] = m.File(fileOutput + id)
	}
	return t, nil
}

// Blocker is a sandbox that can't be handed over, and why.
type Blocker struct {
	Sandbox string `json:"sandbox"`
	Reason  string `json:"reason"`
}

// Blockers lists what would be lost if this node handed over now. It leaves out
// a sandbox that something is being done to, a delete for example: Settle waits
// for that and then looks for itself.
func (n *Node) Blockers() []Blocker {
	out := []Blocker{}
	soon := time.Now().Add(endedSoon)
	for _, e := range n.entries() {
		if !e.op.TryLock() {
			continue
		}
		reason := n.blocks(e, soon)
		e.op.Unlock()
		if reason != "" {
			out = append(out, Blocker{e.id, reason})
		}
	}
	slices.SortFunc(out, func(a, b Blocker) int { return strings.Compare(a.Sandbox, b.Sandbox) })
	return out
}

// blocks says why e can't be handed over, or "". Caller holds e.op. For soon see
// justEnded.
func (n *Node) blocks(e *entry, soon time.Time) string {
	state := e.state.get()
	if state == proto.StateDestroyed {
		return ""
	}
	if n.records != nil && n.records.err != nil {
		return "the node could not read its records when it started; its log says why"
	}
	if state != proto.StateRunning && state != proto.StatePaused {
		return ""
	}
	rt, can := n.successor()
	if !can {
		return "a sandbox of the runtime " + n.cfg.Runtime.Name() + " ends with its node"
	}
	if ml, ok := n.cfg.Runtime.(runtime.MemoryLoader); !ok || !ml.MemoryPending(e.vm()) { // else it is waited for
		if err := rt.Movable(e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) && !n.justEnded(e, soon) {
			return err.Error()
		}
	}
	if n.records == nil {
		return "the node has no data directory of its own"
	}
	return ""
}

// endedSoon is long enough for the runtime to hear that a process ended.
const endedSoon = 100 * time.Millisecond

// justEnded reports whether the VM of e ended by itself. Its process is gone a
// moment before the runtime hears of it, so it looks again until soon, which is
// one time for all sandboxes.
func (n *Node) justEnded(e *entry, soon time.Time) bool {
	for {
		if _, ended := n.exited(e.vm()); ended {
			return true
		}
		if !time.Now().Before(soon) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (n *Node) entries() []*entry {
	n.mu.Lock()
	defer n.mu.Unlock()
	es := make([]*entry, 0, len(n.sbx))
	for _, e := range n.sbx {
		es = append(es, e)
	}
	return es
}

// ---- The process that has the sandboxes ----

// leaving is what Settle and Switch took and Unsettle gives back.
type handingOver struct {
	settled  bool
	switched bool
	places   func() // of the reaper and the trims
	locked   []*entry
	paused   []*handover.Pausable
	quick    bool
	lost     []*entry // that end with this process, see Settle
}

// lockSoon takes e's lock, unless ctx ends first.
func (e *entry) lockSoon(ctx context.Context) error {
	for wait := 100 * time.Microsecond; ; wait = min(2*wait, 5*time.Millisecond) {
		if e.op.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Settle holds requests that make, change or end a sandbox, and waits for those
// under way, for the reaper and for memory that is still being loaded. Requests
// to sandboxes that run go on. An error says what took too long; then everything
// goes on as before. allowLoss lets those of Blockers end with this process.
func (n *Node) Settle(ctx context.Context, allowLoss bool) (err error) {
	rt, ok := n.successor()
	if !ok {
		return fmt.Errorf("node: the runtime %s can't be handed over", n.cfg.Runtime.Name())
	}
	if n.records == nil || n.records.err != nil {
		return errors.New("node: it has no records to hand over")
	}
	cant := func(id, reason string) error { return fmt.Errorf("sandbox %s can't be handed over: %s", id, reason) }
	if b := n.Blockers(); len(b) > 0 && !allowLoss { // before anybody has to wait
		return cant(b[0].Sandbox, b[0].Reason)
	}
	h := &n.leavingFor
	h.settled = true
	defer func() {
		if err != nil {
			n.Unsettle()
		}
	}()
	n.gate.set(gateSettling)
	late := func(what string) error { return fmt.Errorf("%s: %w", what, ctx.Err()) }
	if n.gate.quiet(ctx) != nil {
		return late("a create, a snapshot or another change of a sandbox is still under way")
	}
	for _, e := range n.entries() {
		if r := e.rebuilding(); r != nil {
			select {
			case <-r.done:
			case <-ctx.Done():
				return late("sandbox " + e.id + " is still being rebuilt")
			}
		}
	}
	free, err := takeAll(ctx, n.reaping, n.trimming)
	if err != nil {
		return late("a sandbox is still being hibernated or trimmed")
	}
	h.places = free
	ml, loads := n.cfg.Runtime.(runtime.MemoryLoader)
	var soon time.Time
	for _, e := range n.entries() {
		if loads && ml.MemoryPending(e.vm()) {
			if err := ml.WaitMemory(ctx, e.vm()); ctx.Err() != nil {
				return late("sandbox " + e.id + " just woke, and its memory is still being loaded")
			} else if err != nil {
				n.log.WarnContext(ctx, "the memory of a sandbox that just woke did not come", "sandbox", e.id, "err", err)
			}
		}
		// What began before the gate closed: a request that wakes it.
		if e.lockSoon(ctx) != nil {
			return late("sandbox " + e.id + " is still being woken")
		}
		if !allowLoss || soon.IsZero() { // without allowLoss the first one ends it
			soon = time.Now().Add(endedSoon)
		}
		reason := n.blocks(e, soon)
		e.op.Unlock()
		if reason != "" && !allowLoss {
			return cant(e.id, reason)
		}
		if reason != "" {
			h.lost = append(h.lost, e)
		}
	}
	rt.Settle()
	return nil
}

// takeAll takes every place of these, which nobody then has.
func takeAll(ctx context.Context, all ...chan struct{}) (free func(), err error) {
	var taken []chan struct{}
	free = func() {
		for _, c := range taken {
			<-c
		}
	}
	for _, c := range all {
		for range cap(c) {
			select {
			case c <- struct{}{}:
				taken = append(taken, c)
			case <-ctx.Done():
				free()
				return nil, ctx.Err()
			}
		}
	}
	return free, nil
}

// switchParallel bounds the sandboxes whose state is written at once.
const switchParallel = 64

// Switch holds every request, and returns what the new process needs. Those
// that are under way go on. After an error everything goes on as before.
func (n *Node) Switch(ctx context.Context) (st *HandoverState, files *handover.Files, err error) {
	h := &n.leavingFor
	if !h.settled {
		return nil, nil, errors.New("node: it did not settle")
	}
	files = &handover.Files{}
	defer func() {
		if err != nil {
			files.Close()
			n.Unsettle()
		}
	}()
	h.switched = true
	n.gate.set(gateHeld)
	n.beat.Lock()

	es := n.entries()
	st = &HandoverState{Sandboxes: map[string]HandoverSandbox{}, Ended: map[string]HandoverEnd{}}
	var mu sync.Mutex
	// The files of this moment only have to be right for the next process, not
	// after the machine lost power: the sandboxes would be gone too.
	n.records.quick.Store(true)
	h.quick = true
	errs := make([]error, len(es))
	var wg sync.WaitGroup
	places := make(chan struct{}, switchParallel)
	for i, e := range es {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.lockSoon(ctx); err != nil {
				errs[i] = fmt.Errorf("sandbox %s is busy: %w", e.id, err)
				return
			}
			mu.Lock()
			h.locked = append(h.locked, e)
			mu.Unlock()
			places <- struct{}{}
			defer func() { <-places }()
			errs[i] = n.switchOne(e, st, files, &mu)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	n.mu.Lock()
	for id, s := range n.ended {
		st.Ended[id] = HandoverEnd{s.reason, s.at}
	}
	n.mu.Unlock()
	st.Moves = n.moves.handOver()
	n.authMu.RLock()
	st.Tokens = maps.Clone(n.authTokens)
	n.authMu.RUnlock()
	n.meterAll()
	n.events.end()

	lock, err := copyOf(n.records.lock)
	if err != nil {
		return nil, nil, err
	}
	files.Add(fileRecordsLock, lock)
	return st, files, nil
}

// switchOne writes down one sandbox. Caller holds e.op, and mu guards st and
// files.
func (n *Node) switchOne(e *entry, st *HandoverState, files *handover.Files, mu *sync.Mutex) error {
	_ = n.checkEnded(e)
	state := e.state.get()
	if n.gone(e.id) != nil || state == proto.StateDestroyed || slices.Contains(n.leavingFor.lost, e) {
		return nil // the next process clears it away
	}
	if g := e.guardNow(); g != (savedGuard{}) {
		if err := n.writeGuard(e.id, g); err != nil {
			return fmt.Errorf("sandbox %s: what holds for it: %w", e.id, err)
		}
	}
	e.toldCalled.Store(e.clock.lastCalled.Load())
	if state == proto.StateHibernated {
		if !e.recorded {
			return fmt.Errorf("sandbox %s has no record of its hibernation", e.id)
		}
		n.saveHistory(e)
		mu.Lock()
		defer mu.Unlock()
		st.Hibernated = append(st.Hibernated, e.id)
		return nil
	}
	if e.unusable() != "" {
		mu.Lock()
		defer mu.Unlock()
		st.Unusable = append(st.Unusable, e.id)
		return nil
	}
	if state != proto.StateRunning && state != proto.StatePaused {
		return nil // stuck: what is left of it goes with the next sweep
	}
	err := n.saveRunning(e, e.policy, e.spec)
	if (err != nil || !e.kept) && n.justEnded(e, time.Now().Add(endedSoon)) {
		_ = n.checkEnded(e)
		return nil
	}
	if err != nil {
		return fmt.Errorf("sandbox %s: %w", e.id, err)
	}
	if !e.kept {
		return fmt.Errorf("sandbox %s can't be handed over now", e.id)
	}
	n.saveHistory(e)
	p, ok := e.proxyLn.(*handover.Pausable)
	if !ok {
		return fmt.Errorf("sandbox %s has no egress listener", e.id)
	}
	rt, _ := n.successor()
	out, err := rt.Output(e.vm())
	if err != nil {
		return fmt.Errorf("sandbox %s: %w", e.id, err)
	}
	p.Pause()
	f, err := handover.ListenerFile(p.Listener)
	mu.Lock()
	defer mu.Unlock()
	n.leavingFor.paused = append(n.leavingFor.paused, p)
	if out != nil {
		files.Add(fileOutput+e.id, out)
	}
	if err != nil {
		return fmt.Errorf("sandbox %s: %w", e.id, err)
	}
	files.Add(fileEgress+e.id, f)
	st.Sandboxes[e.id] = HandoverSandbox{
		Open: e.open.Load(), PausedAt: e.pausedAt, BusyAt: e.busyAt.Load(), GuestStale: e.guestStale,
		Execs: e.history.running(), Blocked: e.proxy.Blocked(0),
	}
	return nil
}

// Unsettle takes Settle and Switch back.
func (n *Node) Unsettle() {
	h := &n.leavingFor
	if !h.settled {
		return
	}
	for _, p := range h.paused {
		p.Resume()
	}
	if h.quick {
		n.records.quick.Store(false)
	}
	if h.switched {
		if n.cfg.StateDir != "" {
			n.events.again(n.eventsPath())
		}
		n.beat.Unlock()
	}
	if h.places != nil {
		rt, _ := n.successor()
		rt.Unsettle()
	}
	for _, e := range h.locked {
		n.unkeepOnlyMoved(e)
		e.op.Unlock()
	}
	if h.places != nil {
		h.places()
	}
	*h = handingOver{}
	n.gate.set(gateOpen)
}

// unkeepOnlyMoved removes the record of a sandbox that a process can only take
// from one that still runs. Caller holds e.op.
func (n *Node) unkeepOnlyMoved(e *entry) {
	k, ok := n.cfg.Runtime.(runtime.Keeper)
	if !ok || !e.kept {
		return
	}
	if _, err := k.Keep(e.vm()); errors.Is(err, runtime.ErrNotKept) {
		if err := n.unkeep(e); err != nil {
			n.log.Warn("could not remove a record", "sandbox", e.id, "err", err)
		}
	}
}

// EndedNow says for those that the new process did not get which of them ended
// by themselves meanwhile, and why. A sandbox that didn't makes ok false.
func (n *Node) EndedNow(failed []string) (ended map[string]string, ok bool) {
	ended = map[string]string{}
	for _, id := range failed {
		e, here := n.get(id)
		if !here {
			return nil, false
		}
		reason, gone := n.exited(e.vm())
		if !gone {
			return nil, false
		}
		ended[id] = reason
	}
	return ended, true
}

// Moved is the end of this process's part: the sandboxes are those of the
// process that serves next. tell is how that hears of the connections that are
// still open here.
func (n *Node) Moved(next http.Handler, tell func(kind string, v any) error) {
	h := &n.leavingFor
	n.handedTo.Store(&tell)
	for _, e := range h.locked {
		id := e.id
		in, out := e.proxy.Bytes()
		e.toldIn.Store(in)
		e.toldOut.Store(out)
		e.history.tellEnds(func(o proto.ExecOutput) {
			_ = tell(msgExec, handoverExec{Sandbox: id, Exec: o})
		})
	}
	n.gate.move(next)
	// The runtime first: it would stop to know the VMs.
	rt, _ := n.successor()
	for _, e := range h.lost {
		if err := n.cfg.Runtime.Destroy(context.Background(), e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			n.log.Warn("a sandbox that can't be handed over is still there", "sandbox", e.id, "err", err)
		}
	}
	for _, p := range h.paused {
		p.Close() // this process's copy of it
	}
	rt.Retire()
	n.meter.retire()
	n.records.close()
	if n.stopDials != nil {
		n.stopDials()
	}
	for _, e := range h.locked {
		e.op.Unlock()
	}
	n.beat.Unlock()
	go n.tellNext(tell)
}

// moved reports whether another process has the sandboxes.
func (n *Node) moved() bool { return n.gate.is(gateMoved) }

// What the processes tell each other afterwards.
const (
	// MsgPolicy, to the old one: the policy of a sandbox is another one now.
	MsgPolicy = "policy"
	// MsgRate, to the old one: what a sandbox sends has another limit now.
	MsgRate = "rate"
	// MsgCut, to the old one: a run is over, and with it what is open.
	MsgCut = "cut"

	msgOpen  = "open"  // to the new one: requests under way, by sandbox
	msgBytes = "bytes" // to the new one: egress since the last time
	msgExec  = "exec"  // to the new one: a command has ended
	msgCalls = "calls" // to the new one: when a sandbox was last called
)

type handoverPolicy struct {
	Sandbox string             `json:"sandbox"`
	Policy  proto.EgressPolicy `json:"policy"`
}

type handoverRate struct {
	Sandbox string            `json:"sandbox"`
	Rate    *proto.EgressRate `json:"rate,omitempty"`
}

type handoverExec struct {
	Sandbox string           `json:"sandbox"`
	Exec    proto.ExecOutput `json:"exec"`
}

// tellEvery is how often the old process says what is still open. Shorter in
// tests.
var tellEvery = 500 * time.Millisecond

// tellNext tells the new process what goes on in the connections that this one
// still has, until the link ends.
func (n *Node) tellNext(tell func(kind string, v any) error) {
	last := map[string]int64{}
	es := n.entries()
	for _, e := range es {
		if o := e.open.Load(); o > 0 {
			last[e.id] = o // it knows these
		}
	}
	for range time.Tick(tellEvery) {
		if n.sayOpen(tell, es, last) != nil {
			return
		}
	}
}

func (n *Node) sayOpen(tell func(kind string, v any) error, es []*entry, last map[string]int64) error {
	open, calls, bytes := map[string]int64{}, map[string]int64{}, map[string][2]int64{}
	for _, e := range es {
		if o := e.open.Load(); o != last[e.id] {
			open[e.id], last[e.id] = o, o
		}
		in, out := e.bytes()
		if di, do := in-e.toldIn.Swap(in), out-e.toldOut.Swap(out); di != 0 || do != 0 {
			bytes[e.id] = [2]int64{di, do}
		}
		if c := e.clock.lastCalled.Load(); c != e.toldCalled.Swap(c) {
			calls[e.id] = c
		}
	}
	if len(open) > 0 {
		if err := tell(msgOpen, open); err != nil {
			return err
		}
	}
	if len(calls) > 0 {
		if err := tell(msgCalls, calls); err != nil {
			return err
		}
	}
	if len(bytes) > 0 {
		return tell(msgBytes, bytes)
	}
	return nil
}

// Flush tells the new process what it doesn't know yet, before this one ends.
func (n *Node) Flush() {
	if tell := n.handedTo.Load(); tell != nil {
		_ = n.sayOpen(*tell, n.entries(), map[string]int64{})
	}
}

// ---- The process that takes over ----

// checkTakeover completes Failed: a sandbox that the old process had and this
// one doesn't is one that was not taken.
func (n *Node) checkTakeover() {
	if n.cfg.From == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.cfg.From.State
	for id, s := range st.Ended {
		if n.sbx[id] == nil {
			n.ended[id] = endedSandbox{reason: s.Reason, at: s.At}
		}
	}
	why := "its record is not there"
	if n.records.err != nil {
		why = n.records.err.Error()
	}
	miss := func(id string) {
		if n.sbx[id] == nil && n.failed[id] == "" {
			n.failed[id] = why
		}
	}
	for id := range st.Sandboxes {
		miss(id)
	}
	for _, id := range st.Hibernated {
		miss(id)
	}
}

// fails notes that this process can't take a sandbox that the one before it
// has. It reports whether that is so: then nothing of it may change.
func (n *Node) fails(id string, err error) bool {
	if n.cfg.From == nil {
		return false
	}
	if _, ok := n.cfg.From.State.Sandboxes[id]; !ok {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.failed[id] = err.Error()
	return true
}

// closeMoved ends the connections that a node still has after it handed over.
func (n *Node) closeMoved() {
	n.Flush()
	for _, e := range n.entries() {
		if e.proxySrv != nil {
			e.proxySrv.Close()
		}
		e.proxy.Close()
		e.guestRT.CloseIdleConnections()
	}
}

// OpenEgress is how many connections sandboxes have through this process.
func (n *Node) OpenEgress() (open int) {
	for _, e := range n.entries() {
		if e.proxyConns != nil {
			open += e.proxyConns.Open()
		}
	}
	return open
}

// Failed says which of the sandboxes of Takeover this process could not take,
// and why. The old one decides what that means.
func (n *Node) Failed() map[string]string { return n.failed }

// Own makes this process the owner of what it opened: what New left out for the
// old one's sake is done now. ended are those of Failed that ended meanwhile.
func (n *Node) Own(ended map[string]string) error {
	n.accepts.Store(true)
	for _, e := range n.entries() { // first: what sandboxes open waits for it
		if p, ok := e.proxyLn.(*handover.Pausable); ok {
			p.Resume()
		}
	}
	n.mu.Lock()
	for id, reason := range ended {
		n.rememberEnded(id, reason, time.Now())
		n.cfg.Metrics.Lost(reason)
	}
	n.mu.Unlock()
	for id := range ended {
		if err := n.records.dropRunning(id); err != nil {
			n.log.Warn("could not remove a record", "sandbox", id, "err", err)
		}
	}
	rt, _ := n.successor()
	errs := []error{rt.Own()}
	for _, e := range n.entries() {
		e.op.Lock()
		n.unkeepOnlyMoved(e)
		e.op.Unlock()
	}
	for _, do := range n.later {
		do()
	}
	n.later = nil
	n.owned.Store(true)
	return errors.Join(errs...)
}

// giveBack is Close for a process that did not get to Own: the one before it has
// the sandboxes still.
func (n *Node) giveBack() {
	for _, e := range n.entries() {
		if e.proxySrv != nil {
			e.proxySrv.Close()
		}
		e.proxy.Close()
		if e.guestRT != nil {
			e.guestRT.CloseIdleConnections()
		}
	}
	if rt, ok := n.successor(); ok {
		rt.Retire()
	}
	if n.records != nil {
		n.records.close()
	}
}

// ownLater does it, or leaves it to Own while the process before this one still
// has the sandboxes.
func (n *Node) ownLater(do func()) {
	if n.cfg.From != nil {
		n.later = append(n.later, do)
		return
	}
	do()
}

// SetOlder says how to have the process before this one do something, once it
// has handed over. When ask returns, that process has done it or is gone.
func (n *Node) SetOlder(ask func(kind string, v any)) { n.older.Store(&ask) }

// askOlder has the process before this one see to the connections of a sandbox
// that it still has.
func (n *Node) askOlder(kind string, v any) {
	if ask := n.older.Load(); ask != nil {
		(*ask)(kind, v)
	}
}

// FromNext does what the process that took over asks for.
func (n *Node) FromNext(m *handover.Message) error {
	switch m.Kind {
	case MsgPolicy:
		var p handoverPolicy
		if err := m.Into(&p); err != nil {
			return err
		}
		if e, ok := n.get(p.Sandbox); ok {
			e.proxy.SetPolicy(p.Policy)
		}
	case MsgRate:
		var r handoverRate
		if err := m.Into(&r); err != nil {
			return err
		}
		if e, ok := n.get(r.Sandbox); ok {
			e.out.set(r.Rate)
		}
	case MsgCut:
		var id string
		if err := m.Into(&id); err != nil {
			return err
		}
		if e, ok := n.get(id); ok {
			e.conns.cut()
		}
	default:
		return fmt.Errorf("node: message %q is not known here", m.Kind)
	}
	n.askOlder(m.Kind, m.Data) // one before this may have some too
	return nil
}

// FromOlder notes what the process that handed over says of its connections.
func (n *Node) FromOlder(m *handover.Message) error {
	if tell := n.handedTo.Load(); tell != nil && m.Kind != msgOpen {
		// This process has handed over as well. What is open is in its own count.
		var v json.RawMessage = m.Data
		if m.Kind == msgBytes || m.Kind == msgExec {
			return (*tell)(m.Kind, v)
		}
	}
	switch m.Kind {
	case msgOpen:
		var open map[string]int64
		if err := m.Into(&open); err != nil {
			return err
		}
		for id, o := range open {
			if e, ok := n.get(id); ok {
				e.setOlderOpen(o)
			}
		}
	case msgCalls:
		var calls map[string]int64
		if err := m.Into(&calls); err != nil {
			return err
		}
		for id, c := range calls {
			if e, ok := n.get(id); ok && c > e.clock.lastCalled.Load() {
				e.clock.lastCalled.Store(c)
			}
		}
	case msgBytes:
		var bytes map[string][2]int64
		if err := m.Into(&bytes); err != nil {
			return err
		}
		for id, b := range bytes {
			if e, ok := n.get(id); ok {
				e.olderIn.Add(b[0])
				e.olderOut.Add(b[1])
				n.meter.upTo(e)
			}
		}
	case msgExec:
		var x handoverExec
		if err := m.Into(&x); err != nil {
			return err
		}
		if e, ok := n.get(x.Sandbox); ok {
			n.execEnded(e, x.Exec)
		}
	default:
		return fmt.Errorf("node: message %q is not known here", m.Kind)
	}
	return nil
}

// OlderGone notes that the process that handed over has ended, with every
// connection it had.
func (n *Node) OlderGone() {
	n.older.Store(nil)
	for _, e := range n.entries() {
		e.setOlderOpen(0)
		e.history.interrupt()
	}
	if n.cfg.StateDir == "" {
		return
	}
	dirs, _ := filepath.Glob(filepath.Join(n.cfg.StateDir, workDirName+"*"))
	for _, dir := range dirs {
		if dir != n.workDir && (!n.moved() || filepath.Base(dir) == workDirName) {
			if err := os.RemoveAll(dir); err != nil {
				n.log.Warn("could not delete what the process before this one worked on", "dir", dir, "err", err)
			}
		}
	}
}

func (e *entry) setOlderOpen(o int64) {
	e.touch()
	e.open.Add(o - e.olderOpen.Swap(o))
}

// takeOver gives e what the old process said about it. Nobody else has e yet.
func (n *Node) takeOver(e *entry, s HandoverSandbox) {
	e.setOlderOpenQuietly(s.Open)
	e.busyAt.Store(s.BusyAt)
	if e.state.get() == proto.StatePaused && !s.PausedAt.IsZero() {
		e.pausedAt = s.PausedAt
	}
	e.guestStale = s.GuestStale
	e.proxy.SetBlocked(s.Blocked)
	if len(s.Execs) > 0 {
		n.takeRunning(e, s.Execs)
	}
}

func (e *entry) setOlderOpenQuietly(o int64) {
	e.olderOpen.Store(o)
	e.open.Store(o)
}

// bytes is the egress that this process counts for e: its own, and that of the
// connections that the one before it still has.
func (e *entry) bytes() (in, out int64) {
	in, _ = e.proxy.Bytes()
	return in + e.olderIn.Load(), e.out.total.Load() + e.olderOut.Load()
}

// olderConns is what an entry has of the process that handed over.
type olderConns struct {
	olderOpen         atomic.Int64 // counted in entry.open too
	olderIn, olderOut atomic.Int64 // egress since then
	toldIn, toldOut   atomic.Int64 // what the next process was told
	toldCalled        atomic.Int64 // the last call that it knows of
}

// ---- Commands that run in the old process ----

// running lists the commands that have not ended.
func (h *execHistory) running() (ids []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.runs {
		if r.rec.State == proto.ExecRunning {
			ids = append(ids, r.rec.ID)
		}
	}
	return ids
}

// tellEnds has tell called with each command that ends from now on.
func (h *execHistory) tellEnds(tell func(proto.ExecOutput)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = tell
}

// takeRunning marks the commands that go on in the old process, in the history
// from the file.
func (n *Node) takeRunning(e *entry, ids []string) {
	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	runs, err := n.readHistory(e.id)
	if err != nil {
		n.log.Warn("the exec history of a sandbox is lost", "sandbox", e.id, "err", err)
		return
	}
	h.runs, h.saved, h.elsewhere = runs, false, ids
	for _, r := range h.runs {
		if slices.Contains(ids, r.rec.ID) {
			r.rec.State = proto.ExecRunning
		}
	}
}

// execEnded puts the end of a command from the old process in the history of e.
func (n *Node) execEnded(e *entry, o proto.ExecOutput) {
	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	h.elsewhere = slices.DeleteFunc(h.elsewhere, func(id string) bool { return id == o.ID })
	for _, r := range h.runs {
		if r.rec.ID == o.ID {
			*r = *newRun(o)
		}
	}
	h.trim()
}

// interrupt ends the commands whose process is gone.
func (h *execHistory) interrupt() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.runs {
		if slices.Contains(h.elsewhere, r.rec.ID) && r.rec.State == proto.ExecRunning {
			r.rec.DurationMs = time.Since(r.rec.StartedAt).Milliseconds()
			r.rec.State = proto.ExecInterrupted
		}
	}
	h.elsewhere = nil
}

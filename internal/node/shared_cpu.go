package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// Owners may have to share the CPUs of the node (proto.CPUShared). Then a
// sandbox gets fewer vCPUs than its size says for one of two reasons:
//
//   - The node is busy, and the sandbox takes more than 1 vCPU on average. The
//     node decides that alone, and gives them back when it has room.
//   - It used about all that it had for an hour. That holds for the owner, so the
//     node only says it (NodeEvent.ConstantUse); the gateway keeps it, and tells
//     the nodes of all sandboxes of the owner.
//
// What was used so far is in the file of the guard, so a node that starts again
// goes on counting, and keeps the limits.

// CPUSettings are when a node takes vCPUs from the sandboxes that share them.
type CPUSettings struct {
	// Busy and VeryBusy are from which share of the time on, in percent, some
	// program of the machine has to wait for a CPU (the avg60 of PSI). Limited
	// sandboxes wait too, so the machine is busy only while no more than Spare
	// percent of its CPU time is free as well.
	Busy, VeryBusy, Spare float64
	// BusyAfter is over how long a sandbox has to use more than 1 vCPU, and
	// BusyFor how long it has fewer at most.
	BusyAfter, BusyFor time.Duration
	// ConstantAfter is over how long it has to use 90% of what it has, and
	// ConstantFor for how long its owner has 1 vCPU per sandbox then.
	ConstantAfter, ConstantFor time.Duration
}

// DefaultCPUSettings are those of a node that says nothing else.
var DefaultCPUSettings = CPUSettings{Busy: 40, VeryBusy: 70, Spare: 10, BusyAfter: 15 * time.Minute, BusyFor: 6 * time.Hour,
	ConstantAfter: time.Hour, ConstantFor: 24 * time.Hour}

const constantShare = 0.9

func (s *CPUSettings) fields() (names []string, percents map[string]*float64, times map[string]*time.Duration) {
	return []string{"busy", "very-busy", "spare", "busy-after", "busy-for", "constant-after", "constant-for"},
		map[string]*float64{"busy": &s.Busy, "very-busy": &s.VeryBusy, "spare": &s.Spare},
		map[string]*time.Duration{"busy-after": &s.BusyAfter, "busy-for": &s.BusyFor, "constant-after": &s.ConstantAfter, "constant-for": &s.ConstantFor}
}

// String is what Set takes. It implements flag.Value.
func (s *CPUSettings) String() string {
	if s == nil {
		return ""
	}
	names, percents, times := s.fields()
	var out []string
	for _, name := range names {
		if p := percents[name]; p != nil {
			out = append(out, name+"="+strconv.FormatFloat(*p, 'g', -1, 64))
		} else {
			d := times[name].String()
			if strings.HasSuffix(d, "m0s") {
				d = strings.TrimSuffix(d, "0s")
			}
			if strings.HasSuffix(d, "h0m") {
				d = strings.TrimSuffix(d, "0m")
			}
			out = append(out, name+"="+d)
		}
	}
	return strings.Join(out, ",")
}

// Set changes what v names, as busy=50,busy-for=2h, and leaves the rest.
func (s *CPUSettings) Set(v string) error {
	next := *s
	names, percents, times := next.fields()
	for part := range strings.SplitSeq(v, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch {
		case percents[name] != nil:
			p, err := strconv.ParseFloat(value, 64)
			if err != nil || !(p >= 0 && p <= 100) {
				return fmt.Errorf("%s must be a percentage from 0 to 100", name)
			}
			*percents[name] = p
		case times[name] != nil:
			d, err := time.ParseDuration(value)
			if err != nil || d < time.Second || d > proto.MaxCPULimited {
				return fmt.Errorf("%s must be a time from 1s to %dh", name, proto.MaxCPULimited/time.Hour)
			}
			*times[name] = d
		default:
			return fmt.Errorf("%q is none of %s", name, strings.Join(names, ", "))
		}
	}
	if next.VeryBusy < next.Busy {
		return errors.New("very-busy can't be under busy")
	}
	*s = next
	return nil
}

// ---- what a sandbox used ----

// cpuUse is how long a sandbox ran, the CPU time that it took, and the most that
// it could have taken.
type cpuUse struct {
	Ran  time.Duration `json:"ran"`
	Used time.Duration `json:"used"`
	May  time.Duration `json:"may"`
}

func (u *cpuUse) add(v cpuUse) {
	u.Ran += v.Ran
	u.Used += v.Used
	u.May += v.May
}

// cpuSlots is how many parts a cpuWindow has.
const cpuSlots = 15

// cpuWindow is the use over the last time that a sandbox ran for. While it
// sleeps that stands still.
type cpuWindow struct {
	Slots []cpuUse `json:"slots,omitempty"`
	Last  cpuUse   `json:"last"`
}

// add counts u towards a window of span, and reports whether a slot is over.
func (w *cpuWindow) add(u cpuUse, span time.Duration) bool {
	w.Last.add(u)
	if u.Ran == 0 || w.Last.Ran < span/cpuSlots {
		return false
	}
	w.Slots = append(slices.Clone(w.Slots[max(0, len(w.Slots)-cpuSlots+1):]), w.Last)
	w.Last = cpuUse{}
	return true
}

// whole is the use over span, and false while it has not run for that long.
func (w *cpuWindow) whole(span time.Duration) (sum cpuUse, ok bool) {
	for _, u := range w.Slots {
		sum.add(u)
	}
	return sum, len(w.Slots) == cpuSlots && sum.Ran >= span
}

// savedCPU is what the next process of the node must know.
type savedCPU struct {
	Short cpuWindow `json:"short"`
	Long  cpuWindow `json:"long"`
	Busy  *busyCPU  `json:"busy,omitempty"`
	// Shown is the last limit that was told of.
	Shown *proto.CPULimit `json:"shown,omitempty"`
}

// busyCPU is the limit of a busy node.
type busyCPU struct {
	Very  bool      `json:"very,omitempty"`
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
}

func (b *busyCPU) vcpus(own int) float64 {
	if b.Very {
		return 1
	}
	return max(1, float64(own)/2)
}

// cpuCount is where the counting is. since is zero when the next look begins
// anew: the kernel counts from the boot of the sandbox on.
type cpuCount struct {
	since time.Time
	used  time.Duration
	may   float64
}

func (e *entry) ownCPUs() int { return e.spec.Size().VCPUs }

// cpuLimit is what holds for e now, or nil. Caller holds e.op.
func (e *entry) cpuLimit(now time.Time) *proto.CPULimit {
	g, own := e.guard.CPU, e.ownCPUs()
	if g == nil || own <= 1 {
		return nil
	}
	var out *proto.CPULimit
	if l := g.Limited; l != nil && now.Before(l.Until) {
		out = &proto.CPULimit{VCPUs: 1, Reason: proto.CPUConstantUse, Since: l.Since, Until: l.Until}
	}
	if b := e.cpu.Busy; b != nil && now.Before(b.Until) {
		if v := b.vcpus(own); out == nil || v < out.VCPUs {
			out = &proto.CPULimit{VCPUs: v, Reason: proto.CPUBusyServer, Since: b.Since, Until: b.Until}
		}
	}
	return out
}

// limitVM has the VM of e use what it may now. Caller holds e.op, and e runs or
// is paused.
func (n *Node) limitVM(e *entry, now time.Time) error {
	lim, ok := n.cfg.Runtime.(runtime.CPULimiter)
	if !ok {
		return runtime.ErrNoCPULimit
	}
	vcpus := float64(max(e.ownCPUs(), int(e.burst.Load())))
	if l := e.cpuLimit(now); l != nil {
		vcpus = l.VCPUs
	}
	err := lim.LimitCPU(e.vm(), vcpus)
	switch {
	case err == nil:
		e.counted.may = vcpus
	case !errors.Is(err, runtime.ErrNoCPULimit) && !errors.Is(err, runtime.ErrNotFound):
		n.log.Warn("the vCPUs of a sandbox can't be changed, will retry", "sandbox", e.id, "vcpus", vcpus, "err", err)
	}
	return err
}

// holdCPU has e use what it may, and tells when that changed. Caller holds e.op.
func (n *Node) holdCPU(ctx context.Context, e *entry, now time.Time) {
	switch e.state.get() {
	case proto.StateRunning, proto.StatePaused:
		if err := n.limitVM(e, now); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return // then don't say that it has fewer
		}
	}
	l, was := e.cpuLimit(now), e.cpu.Shown
	if e.shownCPU.Store(l); sameLimit(l, was) {
		return
	}
	e.cpu.Shown = l
	n.keepCPU(e)
	switch {
	case l == nil:
		n.queue(ctx, e, proto.NodeEvent{Type: proto.EventSandboxCPURestored, Reason: was.Reason, At: now.UTC(), CPULimit: was})
	case was == nil || l.VCPUs != was.VCPUs || l.Reason != was.Reason:
		n.log.InfoContext(ctx, "a sandbox has fewer vCPUs", "sandbox", e.id, "vcpus", l.VCPUs, "reason", l.Reason, "until", l.Until)
		n.queue(ctx, e, proto.NodeEvent{Type: proto.EventSandboxCPULimited, Reason: l.Reason, At: now.UTC(), CPULimit: l})
	}
}

func (n *Node) keepCPU(e *entry) {
	if err := n.saveGuard(e); err != nil {
		n.log.Warn("the next start of the node will not know how much CPU a sandbox used", "sandbox", e.id, "err", err)
	}
}

// cpuGuard has g hold for e, in the place of old. Caller holds e.op, and saves
// it and calls holdCPU after that.
func (e *entry) cpuGuard(old, g *proto.CPUGuard) {
	switch {
	case g == nil:
		e.cpu, e.counted = savedCPU{Shown: e.cpu.Shown}, cpuCount{}
	case old != nil && !sameTime(old.Lifted, g.Lifted):
		e.cpu.Long = cpuWindow{}
	}
}

func sameTime(a, b *time.Time) bool { return a == b || a != nil && b != nil && a.Equal(*b) }

func sameLimit(a, b *proto.CPULimit) bool {
	return a == b || a != nil && b != nil && a.VCPUs == b.VCPUs && a.Reason == b.Reason && a.Since.Equal(b.Since) && a.Until.Equal(b.Until)
}

// ---- looking at them ----

// cpuWatch is the state of watchCPUs, which only one goroutine at a time runs.
type cpuWatch struct {
	load   func(now time.Time) (cpuLoad, error)
	next   time.Time
	freeAt time.Time // when the next sandbox may get its vCPUs back
	blind  bool      // load failed, which was logged
	cannot bool      // the runtime can't limit, which was logged

	last    atomic.Pointer[cpuLoad] // what the last look found
	burstAt time.Time               // when the next sandbox may get its burst back
	calmAt  time.Time               // until then bursts were what made the machine busy
}

// cpuLoad is how busy the machine is.
type cpuLoad struct {
	pressure float64 // see CPUSettings.Busy
	free     float64 // percent of the CPU time of the last minute
	cpus     int
}

func (l cpuLoad) busy(s CPUSettings) (busy, very bool) {
	busy = l.pressure >= s.Busy && l.free <= s.Spare
	return busy, busy && l.pressure >= s.VeryBusy
}

// room reports whether the machine can do without a limit that takes vcpus.
func (l cpuLoad) room(s CPUSettings, vcpus float64) bool {
	if busy, _ := l.busy(s); busy {
		return false
	}
	free, all := l.free/100*float64(l.cpus), float64(l.cpus)
	return free >= min(vcpus+all*s.Spare/100, all/2)
}

// cpuLookEvery is how old what the node knows of the CPUs gets.
const cpuLookEvery = 5 * time.Second

// watchCPUs counts what the sandboxes with shared CPUs use, and takes vCPUs from
// them or gives them back.
func (n *Node) watchCPUs(ctx context.Context, now time.Time) {
	w, s := &n.cpus, n.cfg.SharedCPU
	if now.Before(w.next) {
		return
	}
	w.next = now.Add(min(cpuLookEvery, s.BusyAfter/(4*cpuSlots), s.ConstantAfter/(4*cpuSlots)))
	n.mu.Lock()
	es := make([]*entry, 0, len(n.sbx))
	for _, e := range n.sbx {
		es = append(es, e)
	}
	n.mu.Unlock()
	var load *cpuLoad
	if _, ok := n.cfg.Runtime.(runtime.CPUBurster); ok {
		load = n.cpuLoad(now)
		w.last.Store(load)
		if busy, _ := load.busy(s); busy && bursting(es) {
			w.calmAt = now.Add(burstCalm)
		}
	}
	for _, e := range es {
		if !e.op.TryLock() {
			continue // the next look has it
		}
		if n.moved() { // the next process looks at them
			e.op.Unlock()
			return
		}
		switch {
		case e.state.get() == proto.StateDestroyed:
		case e.spec.BurstVCPUs != 0 && load != nil:
			n.lookAtBurst(ctx, e, now, *load)
			if e.guard.CPU != nil {
				n.lookAtCPU(ctx, e, now, *load)
			}
		case e.guard.CPU != nil:
			if load == nil {
				load = n.cpuLoad(now)
			}
			n.lookAtCPU(ctx, e, now, *load)
		case e.cpu.Shown != nil: // it still has fewer: SetGuard could not change that
			n.holdCPU(ctx, e, now)
		}
		e.op.Unlock()
	}
}

// cpuLoad is a machine with nothing to do when nobody can tell.
func (n *Node) cpuLoad(now time.Time) *cpuLoad {
	l, err := n.cpus.load(now)
	if err != nil && !n.cpus.blind {
		n.log.Warn("this machine doesn't say how busy its CPUs are, so no sandbox gets fewer because of that; see sp doctor", "err", err)
	}
	if n.cpus.blind = err != nil; err != nil {
		l = cpuLoad{free: 100, cpus: 1 << 20}
	}
	return &l
}

// lookAtCPU is watchCPUs for one sandbox. Caller holds e.op.
func (n *Node) lookAtCPU(ctx context.Context, e *entry, now time.Time, load cpuLoad) {
	w, s, c := &n.cpus, n.cfg.SharedCPU, &e.cpu
	if e.state.get() == proto.StateRunning {
		used, err := n.cpuSince(e, now)
		if errors.Is(err, runtime.ErrNoCPULimit) {
			if !w.cannot {
				n.log.WarnContext(ctx, "this node can't limit the CPUs of its sandboxes, although owners have to share them", "runtime", n.cfg.Runtime.Name(), "err", err)
			}
			w.cannot = true
			return
		}
		if err != nil {
			n.log.DebugContext(ctx, "how much CPU a sandbox used is not known", "sandbox", e.id, "err", err)
		}
		c.Short.add(used, s.BusyAfter)
		// To use up the few that a busy node leaves is no sign of anything, so that
		// time doesn't count.
		if l := c.Shown; l != nil && l.Reason == proto.CPUBusyServer {
			used = cpuUse{}
		}
		if c.Long.add(used, s.ConstantAfter) {
			if u, ok := c.Long.whole(s.ConstantAfter); ok && float64(u.Used) >= constantShare*float64(u.May) {
				n.usedConstantly(ctx, e, now)
			}
			n.keepCPU(e)
		}
	} else {
		e.counted = cpuCount{}
	}
	own := e.ownCPUs()
	busy, very := load.busy(s)
	switch b := c.Busy; {
	case b != nil && !now.Before(b.Until):
		c.Busy, c.Short = nil, cpuWindow{} // not again at once
		n.keepCPU(e)
	case b != nil && !busy && !now.Before(w.freeAt) && load.room(s, float64(own)-b.vcpus(own)):
		// One at a time: what the next look sees is with this one running.
		c.Busy, w.freeAt = nil, now.Add(s.BusyAfter/cpuSlots)
		n.keepCPU(e)
	case b != nil && very && !b.Very:
		b.Very = true
		n.keepCPU(e)
	case b == nil && busy && !now.Before(w.calmAt) && own > 1 && e.state.get() == proto.StateRunning:
		if u, ok := c.Short.whole(s.BusyAfter); ok && u.Used > u.Ran {
			c.Busy = &busyCPU{Very: very, Since: now.UTC(), Until: now.Add(s.BusyFor).UTC()}
			n.keepCPU(e)
		}
	}
	n.holdCPU(ctx, e, now)
}

// cpuSince is what e used since the last look at it, and begins the next time.
func (n *Node) cpuSince(e *entry, now time.Time) (u cpuUse, err error) {
	lim, ok := n.cfg.Runtime.(runtime.CPULimiter)
	if !ok {
		return u, runtime.ErrNoCPULimit
	}
	was := e.counted
	used, err := lim.CPUUsed(e.vm())
	if err != nil {
		e.counted.since = time.Time{}
		return u, err
	}
	e.counted.since, e.counted.used = now, used
	if was.since.IsZero() || used < was.used || !now.After(was.since) { // or it booted meanwhile
		return u, nil
	}
	ran := now.Sub(was.since)
	return cpuUse{Ran: ran, Used: used - was.used, May: time.Duration(was.may * float64(ran))}, nil
}

// usedConstantly has all sandboxes of the owner of e get 1 vCPU, or keep it for
// longer. This one doesn't wait until the gateway says so.
func (n *Node) usedConstantly(ctx context.Context, e *entry, now time.Time) {
	e.cpu.Long = cpuWindow{}
	l := proto.CPULimited{Since: now.UTC(), Until: now.Add(n.cfg.SharedCPU.ConstantFor).UTC()}
	if was := e.guard.CPU.Limited; was != nil && now.Before(was.Until) {
		l.Since = was.Since
		if was.Until.After(l.Until) {
			l.Until = was.Until
		}
	}
	e.guard.CPU = &proto.CPUGuard{Limited: &l, Lifted: e.guard.CPU.Lifted}
	limit := &proto.CPULimit{VCPUs: 1, Reason: proto.CPUConstantUse, Since: l.Since, Until: l.Until}
	n.log.InfoContext(ctx, "a sandbox used all of its vCPUs for too long", "sandbox", e.id, "until", l.Until)
	n.queue(ctx, e, proto.NodeEvent{Type: proto.EventSandboxCPULimited, Reason: limit.Reason, At: now.UTC(), CPULimit: limit, ConstantUse: true})
	if e.cpuLimit(now) != nil {
		e.cpu.Shown = limit // told
	}
}

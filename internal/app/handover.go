package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// A running server gives its place to a new process (docs/design/UPGRADES.md).
// They talk over a Unix socket of the old one, in these steps:
//
//	new  hello      who it is
//	old  inventory  what there is, and what can't be handed over; the ports
//	new  prepared   it read its flags, opened the database, the certificates...
//	old  settled    no sandbox is being made, changed or ended; the runtime's lock
//	new  opened     it has the runtime
//	old  switch     the sandboxes, their egress listeners, the nodes
//	new  ready      which sandboxes it could not take
//	old  commit
//	new  ack        from here on it is the owner
//
// Until the ack the old process can go on as if nothing had been, and does so
// whatever happens to the new one. After it, it only ends what it has open.

const (
	// DefaultSettleTimeout is how long the old process waits for what changes
	// sandboxes, before it gives the handover up.
	DefaultSettleTimeout = 30 * time.Second
	// DefaultDrainTimeout is how long it then keeps what is open.
	DefaultDrainTimeout = 12 * time.Hour

	prepareLimit = 10 * time.Minute // a migration may take long
	openLimit    = 30 * time.Second
	ackLimit     = 2 * time.Second
	olderLimit   = 2 * time.Second // for a process that handed over to do what it is asked
	releaseLimit = 5 * time.Second
	endLimit     = 5 * time.Second
	// maxOlder is how many processes may still have something open when the next
	// one comes: with two, going back at once cuts nothing either.
	maxOlder = 2
)

// switchLimit is how long requests may wait. Shorter in tests.
var switchLimit = 10 * time.Second

type helloMsg struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	PID      int    `json:"pid"`
	Role     string `json:"role"`
	HA       bool   `json:"ha"`
	Node     string `json:"node,omitempty"` // its id, for a role that has one
	// Door is the socket on which the new process takes what the old one sends on.
	Door      string        `json:"door"`
	AllowLoss bool          `json:"allow_loss"`
	EndOld    bool          `json:"end_old"`
	Settle    time.Duration `json:"settle_timeout"`
}

type inventoryMsg struct {
	Version string `json:"version"`
	PID     int    `json:"pid"`
	// Ports are the listeners that come with it, with the address each was
	// asked for.
	Ports    map[string]string `json:"ports"`
	Blockers []node.Blocker    `json:"blockers,omitempty"`
	// JoinToken is the one that this process printed.
	JoinToken string `json:"join_token,omitempty"`
	// NotifySocket is where systemd listens.
	NotifySocket string `json:"notify_socket,omitempty"`
}

type switchMsg struct {
	Node  *node.HandoverState `json:"node,omitempty"`
	Nodes []gateway.NodeLink  `json:"nodes,omitempty"`
}

type readyMsg struct {
	Failed map[string]string `json:"failed,omitempty"`
}

type commitMsg struct {
	Ended map[string]string `json:"ended,omitempty"`
}

// The messages. msgAbort and msgFailed say why.
const (
	msgHello     = "hello"
	msgStatus    = "status"
	msgInventory = "inventory"
	msgPrepared  = "prepared"
	msgSettled   = "settled"
	msgOpened    = "opened"
	msgSwitch    = "switch"
	msgReady     = "ready"
	msgCommit    = "commit"
	msgAck       = "ack"
	msgAbort     = "abort"

	// After the ack.
	msgReleased = "released" // to the new one: the loops of the old one have ended
	msgOlder    = "older"    // to the old one: what is open?
	msgEnd      = "end"      // to the old one: end now, or have the one before you end
	msgMetrics  = "metrics"  // to the old one: what did you count? To the new one: that, for the last time

	portPrefix  = "port:"
	runtimeLock = "lock:runtime"
)

// expect reads the next message, which has to be of this kind.
func expect(l *handover.Link, kind string, limit time.Duration) (*handover.Message, error) {
	if err := l.SetDeadline(time.Now().Add(limit)); err != nil {
		return nil, err
	}
	defer l.SetDeadline(time.Time{})
	m, err := l.Recv()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, fmt.Errorf("the other process did not say %q within %v", kind, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("the other process is gone (waiting for %q): %w", kind, err)
	}
	if m.Kind == msgAbort {
		var why string
		_ = m.Into(&why)
		m.Close()
		return nil, &refusedError{why}
	}
	if m.Kind != kind {
		m.Close()
		return nil, fmt.Errorf("the other process said %q instead of %q", m.Kind, kind)
	}
	return m, nil
}

// say sends one of the steps. step is for tests: it may cut the link, or wait.
func say(step func(string, *handover.Link), l *handover.Link, kind string, v any, files *handover.Files) error {
	if step == nil {
		return l.Send(kind, v, files)
	}
	step(kind, l)
	err := l.Send(kind, v, files)
	step("after "+kind, l)
	return err
}

// refusedError is why the other side gave the handover up.
type refusedError struct{ why string }

func (e *refusedError) Error() string { return e.why }

// ---- The new process ----

// TakeOptions are the operator's for a handover.
type TakeOptions struct {
	// AllowLoss lets sandboxes that can't be handed over end.
	AllowLoss bool
	// EndOld ends the oldest process that still has something open, when there
	// are too many.
	EndOld bool
	// SettleTimeout is DefaultSettleTimeout when 0.
	SettleTimeout time.Duration
}

// Predecessor is the server whose place this process takes: Config.From.
type Predecessor struct {
	link *handover.Link
	pid  int
	inv  inventoryMsg
	msg  *handover.Message // has the ports
	path string            // the socket of the server
	door *net.UnixListener // for what it sends on
	at   string            // the socket of door

	limit             time.Duration // for the old process to settle
	step              func(string, *handover.Link)
	unwatch           func() bool // has the end of Precede's ctx change nothing more
	settled, switched bool
	lock              *handover.Message
	state             switchMsg
	files             *handover.Message
}

// Precede says hello to the server that instance names on dataDir. Then Start
// takes its place, with Config.From. When ctx ends before that, it gives up.
func Precede(ctx context.Context, cfg Config, opt TakeOptions) (*Predecessor, error) {
	path, err := handover.SocketPath(cfg.DataDir, instanceOf(&cfg))
	if err != nil {
		return nil, err
	}
	c, err := handover.Dial(ctx, path)
	if err != nil {
		return nil, err
	}
	if opt.SettleTimeout <= 0 {
		opt.SettleTimeout = DefaultSettleTimeout
	}
	p := &Predecessor{link: handover.NewLink(c), path: path, limit: opt.SettleTimeout, step: cfg.onStep}
	p.unwatch = context.AfterFunc(ctx, func() { p.link.Close() })
	fail := func(err error) (*Predecessor, error) {
		p.Close()
		return nil, err
	}
	if p.pid, err = handover.PeerPID(c); err != nil {
		return fail(err)
	}
	doorPath, err := handover.DoorPath(cfg.DataDir, instanceOf(&cfg))
	if err != nil {
		return fail(err)
	}
	// It is there from now on; what comes before this process serves waits.
	if p.door, err = handover.Replace(doorPath); err != nil {
		return fail(err)
	}
	p.at = doorPath
	if err := say(p.step, p.link, msgHello, helloMsg{Protocol: handover.Protocol, Version: version.Version, PID: os.Getpid(), Role: roleOf(&cfg), HA: cfg.HA, Node: nodeOf(&cfg),
		Door: doorPath, AllowLoss: opt.AllowLoss, EndOld: opt.EndOld, Settle: opt.SettleTimeout}, nil); err != nil {
		return fail(err)
	}
	if p.msg, err = expect(p.link, msgInventory, openLimit); err != nil {
		return fail(err)
	}
	if err := p.msg.Into(&p.inv); err != nil {
		return fail(err)
	}
	if p.pid == 0 {
		p.pid = p.inv.PID
	}
	if p.inv.NotifySocket != "" {
		os.Setenv("NOTIFY_SOCKET", p.inv.NotifySocket)
	}
	return p, nil
}

// Version is that of the server whose place is taken.
func (p *Predecessor) Version() string { return p.inv.Version }

// Close gives the handover up, unless the place is taken already.
func (p *Predecessor) Close() {
	p.link.Close()
	if p.door != nil {
		os.Remove(p.at)
		p.door.Close()
	}
	for _, m := range []*handover.Message{p.msg, p.lock, p.files} {
		if m != nil {
			m.Close()
		}
	}
}

// abort tells the old process why this one gives up.
func (p *Predecessor) abort(why error) {
	_ = p.link.SetDeadline(time.Now().Add(time.Second))
	_ = p.link.Send(msgAbort, why.Error(), nil)
	p.Close()
}

// port returns the listener that the old process has for addr, or nil.
func (p *Predecessor) port(name, addr string) (net.Listener, error) {
	if p == nil || p.inv.Ports[name] != addr {
		return nil, nil
	}
	f := p.msg.File(portPrefix + name)
	if f == nil {
		return nil, nil
	}
	return handover.Listener(f)
}

// settle has the old process hold what changes sandboxes, and returns the lock of
// its runtime, if that has one. The database is open by then, and so is all else
// that takes long or can fail.
func (p *Predecessor) settle() (*os.File, error) {
	if !p.settled {
		if err := say(p.step, p.link, msgPrepared, nil, nil); err != nil {
			return nil, err
		}
		m, err := expect(p.link, msgSettled, p.limit+endLimit)
		if err != nil {
			return nil, err
		}
		p.settled, p.lock = true, m
	}
	return p.lock.File(runtimeLock), nil
}

// takeState has the old process switch, once this one has its runtime.
func (p *Predecessor) takeState() error {
	if p.switched {
		return nil
	}
	if err := say(p.step, p.link, msgOpened, nil, nil); err != nil {
		return err
	}
	m, err := expect(p.link, msgSwitch, switchLimit)
	if err != nil {
		return err
	}
	p.switched, p.files = true, m
	return m.Into(&p.state)
}

// takeNode returns what goes into the node.
func (p *Predecessor) takeNode() (*node.Takeover, error) {
	if err := p.takeState(); err != nil {
		return nil, err
	}
	if p.state.Node == nil {
		return nil, errors.New("the running server has no node to hand over")
	}
	return node.TakeoverFrom(*p.state.Node, p.files)
}

// takePlace is the end of Start for a process with Config.From.
func (a *App) takePlace(cfg *Config) error {
	p := cfg.From
	if _, err := p.settle(); err != nil {
		return err
	}
	if err := p.takeState(); err != nil {
		return err
	}
	var ready readyMsg
	if a.Node != nil {
		ready.Failed = a.Node.Failed()
	}
	if a.Gateway != nil {
		a.Gateway.TakeNodes(p.state.Nodes)
	}
	if err := say(p.step, p.link, msgReady, ready, nil); err != nil {
		return err
	}
	m, err := expect(p.link, msgCommit, switchLimit)
	if err != nil {
		return err
	}
	var commit commitMsg
	if err := m.Into(&commit); err != nil {
		return err
	}
	if !p.unwatch() {
		return context.Canceled
	}
	if err := say(p.step, p.link, msgAck, nil, nil); err != nil {
		return err
	}
	// From here on nothing may fail: there is no other owner.
	a.waiting = false
	old := &older{pid: p.pid, version: p.inv.Version, since: time.Now(), released: make(chan struct{})}
	if p.pid != os.Getpid() {
		if old.proc, err = handover.OpenProcess(p.pid); err != nil {
			cfg.Logger.Warn("the process before this one can't be watched", "pid", p.pid, "err", err)
		}
	}
	old.peer = handover.NewPeer(p.link, func(m *handover.Message) (any, error) { return nil, a.fromOlder(old, m) })
	a.older.Store(old)
	if a.Node != nil {
		a.Node.SetOlder(func(kind string, v any) { a.askOlder(old, kind, v) })
		if err := a.Node.Own(commit.Ended); err != nil {
			cfg.Logger.Error("what the last process left could not all be removed", "err", err)
		}
	}
	a.doorSrv = &http.Server{Handler: handover.Doors(a.handlers), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: idleTimeout}
	go a.doorSrv.Serve(p.door)
	a.doorPath = p.at
	p.msg.Close()
	p.lock.Close()
	p.files.Close()
	for _, do := range a.onOwn {
		do()
	}
	a.onOwn = nil
	go func() {
		// The loops of two gateways would do the same work twice.
		select {
		case <-old.released:
		case <-old.peer.Done():
		case <-time.After(releaseLimit):
		}
		for _, do := range a.onRelease {
			do()
		}
	}()
	go func() {
		<-old.peer.Done()
		a.older.CompareAndSwap(old, nil)
		if a.Node != nil {
			a.Node.OlderGone()
		}
		if old.proc != nil {
			old.proc.Close()
		}
		cfg.Logger.Info("the process before this one has ended", "version", old.version, "pid", old.pid)
	}()
	cfg.Logger.Info("took over from the running server", "version", p.inv.Version, "pid", p.pid)
	return nil
}

// own does it now, or once this process has taken the place of another.
func (a *App) own(cfg *Config, do func()) {
	if cfg.From == nil {
		do()
		return
	}
	a.onOwn = append(a.onOwn, do)
}

// release is own for what must not run in two processes at once, not even for a
// moment.
func (a *App) release(cfg *Config, do func()) {
	if cfg.From == nil {
		do()
		return
	}
	a.onRelease = append(a.onRelease, do)
}

// listen opens a port, or takes it from the process before this one.
func (a *App) listen(cfg *Config, name, addr string) (net.Listener, error) {
	ln, err := cfg.From.port(name, addr)
	if err != nil {
		return nil, err
	}
	if ln == nil {
		if ln, err = listenTCP(addr, cfg.ReusePort); err != nil {
			return nil, err
		}
	}
	a.named = append(a.named, namedPort{name, addr, ln})
	return ln, nil
}

type namedPort struct {
	name, addr string
	ln         net.Listener
}

// door is the handler of a port, which sends everything on once this process
// has handed over.
func (a *App) door(name string, h http.Handler) http.Handler {
	d := handover.NewDoor(name, h)
	if a.handlers == nil {
		a.handlers = map[string]http.Handler{}
	}
	a.handlers[name] = d // of a chain of processes too
	a.doors = append(a.doors, d)
	return d
}

// ---- The process before this one ----

// older is a process that handed over and still has something open.
type older struct {
	peer     *handover.Peer
	proc     *handover.Process
	pid      int
	version  string
	since    time.Time
	released chan struct{}
	once     sync.Once
}

func (a *App) fromOlder(o *older, m *handover.Message) error {
	if m.Kind == msgReleased {
		o.once.Do(func() { close(o.released) })
		return nil
	}
	if m.Kind == msgMetrics {
		return a.olderCounted(m)
	}
	if a.Node == nil {
		return nil
	}
	return a.Node.FromOlder(m)
}

// askOlder has the older process do something. When it doesn't answer, it is
// ended: what it still lets through is no longer allowed.
func (a *App) askOlder(o *older, kind string, v any) {
	err := o.peer.Ask(context.Background(), kind, v, nil, olderLimit)
	if err == nil {
		return
	}
	select {
	case <-o.peer.Done():
		return // gone, and its connections with it
	default:
	}
	a.log.Error("the process before this one does not answer and is ended", "pid", o.pid, "err", err)
	if o.proc != nil {
		if err := o.proc.Kill(endLimit); err != nil {
			a.log.Error("it could not be ended", "pid", o.pid, "err", err)
		}
	}
	o.peer.Close()
}

// OlderStatus is what a process that handed over still has.
type OlderStatus struct {
	Version string         `json:"version"`
	PID     int            `json:"pid"`
	Until   time.Time      `json:"until,omitzero"`
	Open    map[string]int `json:"open"` // empty: only idle connections of clients
}

// olders lists the processes before this one, the latest first.
func (a *App) olders() []OlderStatus {
	list := []OlderStatus{}
	if o := a.older.Load(); o != nil {
		if err := o.peer.Ask(context.Background(), msgOlder, nil, &list, olderLimit); err != nil {
			list = []OlderStatus{{Version: o.version, PID: o.pid, Open: map[string]int{}}}
		}
	}
	return list
}

// ---- The process that hands over ----

// serveHandover waits for a process that wants to take the place of this one.
func (a *App) serveHandover(ln *net.UnixListener) {
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		go a.answerSuccessor(c)
	}
}

func (a *App) answerSuccessor(c *net.UnixConn) {
	l := handover.NewLink(c)
	kept := false
	defer func() {
		if !kept {
			l.Close()
		}
	}()
	pid, err := handover.PeerPID(c)
	if err != nil {
		a.log.Warn("a handover was refused", "err", err)
		return
	}
	_ = l.SetDeadline(time.Now().Add(openLimit))
	m, err := l.Recv()
	if err != nil {
		return // it only looked whether somebody is there
	}
	_ = l.SetDeadline(time.Time{})
	defer m.Close()
	switch m.Kind {
	case msgStatus:
		_ = l.Send(msgStatus, a.answerStatus(m.Data), nil)
	case msgHello:
		var h helloMsg
		if err := m.Into(&h); err != nil {
			_ = l.Send(msgAbort, err.Error(), nil)
			return
		}
		if pid == 0 {
			pid = h.PID
		}
		if !a.handing.TryLock() {
			_ = l.Send(msgAbort, "another handover is under way, or was already done", nil)
			return
		}
		err := a.handOver(l, pid, h)
		if err != nil {
			a.log.Error("the handover failed, this process goes on", "to", h.Version, "err", err)
			a.handing.Unlock()
			return
		}
		kept = true // and a.handing stays locked: there is nothing more to hand over
	}
}

// handOver gives this process's place to the one on l. After an error it has it
// still, and that one is gone.
func (a *App) handOver(l *handover.Link, pid int, h helloMsg) (err error) {
	started := time.Now()
	var proc *handover.Process
	if pid != os.Getpid() { // else a test
		if proc, err = handover.OpenProcess(pid); err != nil {
			return err
		}
		defer proc.Close()
	}
	settled := false
	defer func() {
		if err == nil {
			return
		}
		var said *refusedError
		if !errors.As(err, &said) { // else it knows
			_ = l.SetDeadline(time.Now().Add(time.Second))
			_ = l.Send(msgAbort, err.Error(), nil)
		}
		if proc != nil && settled {
			// It has the runtime open. Two must not have it.
			a.awaitEnd(l)
			if kerr := proc.Kill(endLimit); kerr != nil {
				a.log.Error("the process that failed to take over is still there", "pid", pid, "err", kerr)
			}
		}
		if a.Gateway != nil {
			a.Gateway.KeepNodes()
		}
		if a.Node != nil {
			a.Node.Unsettle()
		}
	}()

	if os.Getenv("NOTIFY_SOCKET") != "" && !handover.SameCgroup(pid) {
		return errors.New("the new process is not in the systemd unit of this one: use systemctl reload")
	}
	if h.Protocol != handover.Protocol {
		return fmt.Errorf("Safepit %s can't take over from %s while it runs: they don't have the same handover protocol (%d and %d); restart the server instead",
			h.Version, version.Version, h.Protocol, handover.Protocol)
	}
	if h.Role != a.cfg.Role || h.HA != a.cfg.HA {
		return fmt.Errorf("the running server has --role=%s and --ha=%v, the new one --role=%s and --ha=%v: restart the server to change that",
			a.cfg.Role, a.cfg.HA, h.Role, h.HA)
	}
	if own := nodeOf(&a.cfg); h.Node != own {
		return fmt.Errorf("the node is %q here and %q in the new process: its sandboxes belong to its id (--id)", own, h.Node)
	}
	if err := a.canHandOver(); err != nil {
		return err
	}
	if old := a.olders(); len(old) >= maxOlder {
		// One that only has clients' idle connections may go.
		if n := len(old); !h.EndOld && len(old[n-1].Open) > 0 {
			return fmt.Errorf("%d processes from before still have connections open (sp server status shows them): wait for them, or end the oldest with --end-old", n)
		}
		if o := a.older.Load(); o != nil {
			if err := o.peer.Ask(context.Background(), msgEnd, false, nil, endLimit); err != nil {
				return fmt.Errorf("end the oldest process: %w", err)
			}
		}
	}
	inv := inventoryMsg{Version: version.Version, PID: os.Getpid(), Ports: map[string]string{}, JoinToken: a.JoinToken, NotifySocket: os.Getenv("NOTIFY_SOCKET")}
	var ports handover.Files
	defer ports.Close()
	if a.Node != nil {
		inv.Blockers = a.Node.Blockers()
	}
	if len(inv.Blockers) > 0 && !h.AllowLoss {
		b := inv.Blockers[0]
		more := ""
		if n := len(inv.Blockers) - 1; n > 0 {
			more = fmt.Sprintf(" (and %d more)", n)
		}
		return fmt.Errorf("sandbox %s%s can't be handed over: %s; --allow-loss ends it", b.Sandbox, more, b.Reason)
	}
	for _, p := range a.named {
		f, err := handover.ListenerFile(p.ln)
		if err != nil {
			return err
		}
		inv.Ports[p.name] = p.addr
		ports.Add(portPrefix+p.name, f)
	}
	if err := say(a.cfg.onStep, l, msgInventory, inv, &ports); err != nil {
		return err
	}
	if _, err := expect(l, msgPrepared, prepareLimit); err != nil {
		return err
	}

	// Settle.
	settled = true
	var lock handover.Files
	defer lock.Close()
	if a.Node != nil {
		if h.Settle <= 0 {
			h.Settle = DefaultSettleTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), h.Settle)
		defer cancel()
		if err := a.Node.Settle(ctx, h.AllowLoss); err != nil {
			return err
		}
		f, err := a.rt.LockFile()
		if err != nil {
			return err
		}
		if f != nil {
			lock.Add(runtimeLock, f)
		}
	}
	if err := say(a.cfg.onStep, l, msgSettled, nil, &lock); err != nil {
		return err
	}
	if _, err := expect(l, msgOpened, openLimit); err != nil {
		return err
	}

	// Switch: from here to the commit every request waits.
	began := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), began.Add(switchLimit))
	defer cancel()
	left := func() time.Duration { return max(time.Until(began.Add(switchLimit)), time.Millisecond) }
	var st switchMsg
	files := &handover.Files{}
	if a.Node != nil {
		if st.Node, files, err = a.Node.Switch(ctx); err != nil {
			return err
		}
	}
	if a.Gateway != nil {
		if st.Nodes, err = a.Gateway.GiveNodes(ctx); err != nil {
			return err
		}
	}
	_ = l.SetDeadline(time.Now().Add(left()))
	err = say(a.cfg.onStep, l, msgSwitch, st, files)
	files.Close()
	_ = l.SetDeadline(time.Time{})
	if err != nil {
		return err
	}
	m, err := expect(l, msgReady, left())
	if err != nil {
		return err
	}
	var ready readyMsg
	if err := m.Into(&ready); err != nil {
		return err
	}
	var commit commitMsg
	if len(ready.Failed) > 0 {
		var ids []string
		var why error
		for id, reason := range ready.Failed {
			ids = append(ids, id)
			why = fmt.Errorf("the new process can't take sandbox %s: %s", id, reason)
		}
		ended, ok := a.Node.EndedNow(ids)
		if !ok {
			return why
		}
		commit.Ended = ended
	}
	if err := say(a.cfg.onStep, l, msgCommit, commit, nil); err != nil {
		return err
	}
	if _, err := expect(l, msgAck, ackLimit); err != nil {
		// It may have sent one all the same. Only once it is dead is that sure.
		if proc != nil {
			if kerr := proc.Kill(endLimit); kerr != nil {
				a.log.Error("the process that did not answer is still there", "pid", pid, "err", kerr)
			}
			if _, late := expect(l, msgAck, time.Second); late == nil {
				a.log.Error("the new process took over and died: this one ends, so that the service starts again")
				os.Exit(1)
			}
		}
		return err
	}
	a.handedOver(l, h, began, started)
	return nil
}

// awaitEnd gives the other process a moment to end by itself, and to say why.
func (a *App) awaitEnd(l *handover.Link) {
	_ = l.SetDeadline(time.Now().Add(time.Second))
	for {
		m, err := l.Recv()
		if err != nil {
			return
		}
		m.Close()
	}
}

// canHandOver says what about this server only a restart can change.
func (a *App) canHandOver() error {
	switch {
	case a.tmp != "":
		return errors.New("a server without --data-dir can't be handed over")
	case os.Getpid() == 1:
		return errors.New("it is the first process of its container, which ends with it: replace the container")
	case os.Getenv("NOTIFY_SOCKET") == "" && os.Getenv("INVOCATION_ID") != "" && os.Getppid() == 1:
		return errors.New("its systemd unit is not of Type=notify, and would end with it: restart it with the unit of this version")
	case a.Store != nil && !storeShared(a.Store):
		return errors.New("--store=file and --store=memory are for one process: the server can't be handed over")
	}
	return nil
}

// handedOver is what follows the ack.
func (a *App) handedOver(l *handover.Link, h helloMsg, began, started time.Time) {
	fwd := handover.NewForward(h.Door)
	peer := handover.NewPeer(l, a.fromNext)
	for _, d := range a.doors {
		d.Move(fwd)
	}
	if a.Gateway != nil {
		a.Gateway.Moved(fwd)
	}
	if a.Node != nil {
		a.stopReaper()
		a.Node.Moved(fwd.Door("node"), peer.Tell)
	}
	held := time.Since(began)
	a.closePorts()
	if a.lnMetrics != nil {
		a.lnMetrics.Close()
	}
	if a.nodePort != nil {
		a.nodePort.Close()
	}
	a.handoverLn.Close()
	_ = peer.Tell(msgReleased, nil)
	if err := errors.Join(handover.Notify("MAINPID="+fmt.Sprint(h.PID)), handover.NotifyBarrier(endLimit)); err != nil {
		a.log.Error("systemd was not told about the new process", "err", err)
	}
	a.log.Info("handed over to a new process", "version", h.Version, "pid", h.PID,
		"held_ms", held.Milliseconds(), "took_ms", time.Since(started).Milliseconds())
	a.next.Store(&next{peer: peer, since: time.Now(), until: time.Now().Add(cmp.Or(a.cfg.HandedOverFor, DefaultDrainTimeout))})
	close(a.handed)
}

// next is the process that took over.
type next struct {
	peer         *handover.Peer
	since, until time.Time
}

// fromNext answers the process that took over.
func (a *App) fromNext(m *handover.Message) (any, error) {
	switch m.Kind {
	case msgMetrics:
		a.askCounted(context.Background())
		return a.cfg.metrics.Snapshot(), nil
	case msgOlder:
		self := OlderStatus{Version: version.Version, PID: os.Getpid(), Open: a.open()}
		if n := a.next.Load(); n != nil {
			self.Until = n.until
		}
		return append([]OlderStatus{self}, a.olders()...), nil
	case msgEnd:
		o := a.older.Load()
		if o == nil {
			a.endNow()
			return nil, nil
		}
		// The oldest one, and it is gone when this returns.
		if err := o.peer.Tell(msgEnd, nil); err != nil {
			return nil, err
		}
		select {
		case <-o.peer.Done():
			return nil, nil
		case <-time.After(endLimit):
			return nil, handover.ErrNoAnswer
		}
	}
	if a.Node == nil {
		return nil, nil
	}
	return nil, a.Node.FromNext(m)
}

func (a *App) endNow() { a.endOnce.Do(func() { close(a.end) }) }

// HandedOver is closed once another process has the place of this one. What is
// left is Retire.
func (a *App) HandedOver() <-chan struct{} { return a.handed }

// open is what clients and sandboxes have open through this process, by kind.
func (a *App) open() map[string]int {
	open := map[string]int{}
	if a.Gateway != nil {
		open = a.Gateway.Open()
	} else if a.Node != nil {
		open = a.Node.Open()
	}
	if a.Node != nil {
		if n := a.Node.OpenEgress(); n > 0 {
			open["egress"] = n
		}
	}
	for _, d := range a.doors {
		if n := d.Open(); n > 0 {
			open["sent on"] += n
		}
	}
	return open
}

// busy reports whether something may still come or go through this process.
func (a *App) busy() bool {
	if a.older.Load() != nil || len(a.open()) > 0 || a.conns.any() {
		return true
	}
	// Gateways elsewhere close the tunnels that they have parked here, once they
	// hear of the new process. A request may be on its way in one until then.
	return a.Node != nil && (len(a.Node.Open()) > 0 || a.Node.Tunnels() > 0 && time.Since(a.next.Load().since) < tunnelLinger)
}

// Retire ends a process that has handed over, once nothing is open here any more,
// or when ctx, its time or the process that took over ends.
func (a *App) Retire(ctx context.Context) {
	defer a.Close()
	n := a.next.Load()
	defer func() {
		if a.cfg.metrics != nil {
			_ = n.peer.Tell(msgMetrics, a.cfg.metrics.Snapshot())
		}
	}()
	ctx, cancel := context.WithDeadline(ctx, n.until)
	defer cancel()
	go func() {
		select {
		case <-a.end:
		case <-n.peer.Done(): // whoever took over is gone, and could not say what is allowed now
		case <-ctx.Done():
		}
		cancel()
	}()
	if a.cfg.HA {
		// The new process is one more replica, whether the store has it already or
		// not: this one drains.
		a.Gateway.StartDraining(ctx, "")
		a.Gateway.HandOver(ctx, true)
	}
	tick := time.NewTicker(retirePoll)
	defer tick.Stop()
	for quiet := 0; quiet < 2; {
		select {
		case <-ctx.Done():
			if open := a.open(); len(open) > 0 {
				a.log.Warn("what is still open here is cut", "open", open)
			}
			return
		case <-tick.C:
		}
		if quiet++; a.busy() {
			quiet = 0
		}
	}
	a.log.Info("nothing is open here any more")
	if a.Gateway != nil {
		a.Gateway.LeaveCluster(ctx)
	}
	if a.Node != nil {
		grace, cancel := context.WithTimeout(ctx, cutGrace)
		defer cancel()
		a.Node.CloseTunnels(grace)
	}
}

// awaitOlder waits for the commands that the processes before this one still
// have: they need the sandboxes here.
func (a *App) awaitOlder(ctx context.Context) {
	for a.older.Load() != nil && slices.ContainsFunc(a.olders(), func(o OlderStatus) bool { return o.Open["exec"] > 0 }) {
		if sleep(ctx, retirePoll); ctx.Err() != nil {
			return
		}
	}
}

// tunnelLinger is longer than a gateway keeps a tunnel that nothing uses.
const tunnelLinger = 35 * time.Second

const retirePoll = 250 * time.Millisecond

// ---- Status ----

// Status is what `sp server status` shows of this process.
type Status struct {
	Version   string         `json:"version"`
	PID       int            `json:"pid"`
	Since     time.Time      `json:"since"`
	Role      string         `json:"role"`
	URL       string         `json:"url,omitempty"` // of the gateway, on this machine
	Old       []OlderStatus  `json:"old"`
	Sandboxes map[string]int `json:"sandboxes"`
	// Ended are those that ended by themselves since this process serves, and
	// why.
	Ended map[string]string `json:"ended,omitempty"`
	// Blockers are the sandboxes that a handover would end.
	Blockers []node.Blocker `json:"blockers"`
	// Restart is why this server can only be restarted, "" when it can be handed
	// over.
	Restart string `json:"restart,omitempty"`
}

// Status describes this process.
func (a *App) Status() Status {
	st := Status{Version: version.Version, PID: os.Getpid(), Since: a.since, Role: a.cfg.Role, URL: a.listenURL, Old: a.olders(),
		Sandboxes: map[string]int{}, Blockers: []node.Blocker{}}
	if err := a.canHandOver(); err != nil {
		st.Restart = err.Error()
	}
	if a.Node != nil {
		for _, s := range []string{proto.StateRunning, proto.StatePaused, proto.StateHibernated, proto.StateError} {
			st.Sandboxes[s] = 0
		}
		for _, s := range a.Node.List() {
			st.Sandboxes[s.State]++
		}
		st.Ended = a.Node.EndedSince(a.since)
		st.Blockers = a.Node.Blockers()
	}
	return st
}

// ReadStatus asks the server that instance names on dataDir. It answers as raw
// JSON, which a newer server may have more in.
func ReadStatus(ctx context.Context, dataDir, instance string) (json.RawMessage, error) {
	return askStatus(ctx, dataDir, instance, nil)
}

func askStatus(ctx context.Context, dataDir, instance string, query any) (json.RawMessage, error) {
	path, err := handover.SocketPath(dataDir, instance)
	if err != nil {
		return nil, err
	}
	c, err := handover.Dial(ctx, path)
	if err != nil {
		return nil, err
	}
	l := handover.NewLink(c)
	defer l.Close()
	if _, err := handover.PeerPID(c); err != nil {
		return nil, err
	}
	if err := l.Send(msgStatus, query, nil); err != nil {
		return nil, err
	}
	m, err := expect(l, msgStatus, 10*time.Second)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	return m.Data, nil
}

// openHandover lets a later process take the place of this one.
func (a *App) openHandover(cfg *Config) {
	if cfg.NoHandover || a.tmp != "" {
		return
	}
	if cfg.From == nil {
		handover.CleanDoors(cfg.DataDir)
	}
	path, err := handover.SocketPath(cfg.DataDir, instanceOf(cfg))
	if err == nil {
		open := handover.Listen
		if cfg.From != nil {
			open = handover.Replace // in place of that of the old process
		}
		a.handoverLn, err = open(path)
		a.handoverPath = path
	}
	if err != nil {
		cfg.Logger.Warn("this server can only be restarted, not handed over to a new version", "err", err)
		return
	}
	go a.serveHandover(a.handoverLn)
}

func instanceOf(cfg *Config) string {
	if cfg.Instance != "" {
		return cfg.Instance
	}
	return roleOf(cfg)
}

// nodeOf is the id of the node in the process, "" without one.
func nodeOf(cfg *Config) string {
	switch {
	case roleOf(cfg) == "gateway":
		return ""
	case cfg.NodeID != "":
		return cfg.NodeID
	}
	h, _ := os.Hostname()
	return sanitizeID(h)
}

func roleOf(cfg *Config) string { return orDefault(cfg.Role, "all") }

// nonHAJoinToken is resolveNonHAJoinToken, which keeps the token that the
// process before this one made.
func (a *App) nonHAJoinToken(ctx context.Context, st store.Store, cfg *Config) (joinTokenResolution, error) {
	js, ok := st.(store.JoinTokenStore)
	if ok && cfg.JoinToken == "" && cfg.From != nil && cfg.From.inv.JoinToken != "" {
		tok := cfg.From.inv.JoinToken
		if t, err := js.GetJoinTokenByHash(ctx, store.HashKey(tok)); err == nil && t.RevokedAt == nil && (t.ExpiresAt == nil || time.Now().Before(*t.ExpiresAt)) {
			return joinTokenResolution{AppToken: tok}, nil
		}
	}
	return resolveNonHAJoinToken(ctx, st, cfg.JoinToken, cfg.Region, cfg.JoinTokenTTL)
}

func storeShared(st store.Store) bool {
	s, ok := st.(store.SharedStore)
	return ok && s.Shared()
}

// closeHandover ends what this file opened.
func (a *App) closeHandover() {
	if a.handoverLn != nil {
		if a.next.Load() == nil {
			os.Remove(a.handoverPath)
		}
		a.handoverLn.Close()
	}
	if a.doorSrv != nil {
		a.doorSrv.Close()
		os.Remove(a.doorPath)
	}
	if n := a.next.Load(); n != nil {
		n.peer.Close()
	}
	if o := a.older.Load(); o != nil {
		o.peer.Close() // it ends as well
	}
}

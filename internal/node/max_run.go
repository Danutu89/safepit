package node

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

// The owner of a sandbox may let it run only for so long (proto.MaxRun): from
// when it was made, woken or resumed, and longer while it is called from
// outside, but not for ever. Then it is paused, whatever goes on in it, and the
// next call has it run again.

const (
	// clockSaved is how old the last call on disk may be. Until then a node that
	// ends without a word gives the sandbox that much less.
	clockSaved = 30 * time.Second
	// unreadAfter is how long a sandbox may run on because it doesn't give the
	// sessions of its agents.
	unreadAfter = time.Minute
	killTimeout = 5 * time.Second
)

// runClock is since when a sandbox runs, and when it was last called. The first
// three are read without entry.op.
type runClock struct {
	max        atomic.Pointer[proto.MaxRun]
	began      atomic.Int64
	lastCalled atomic.Int64
	written    int64 // lastCalled as it is on disk
	// unread: it was paused although an agent session may still be in its memory,
	// so that must not go to a snapshot.
	unread bool
}

type savedClock struct {
	Began  int64 `json:"run_began,omitempty"`
	Called int64 `json:"run_called,omitempty"`
	Unread bool  `json:"unread,omitempty"`
}

func (c *runClock) saved() savedClock {
	c.written = c.lastCalled.Load()
	return savedClock{c.began.Load(), c.written, c.unread}
}

func (c *runClock) take(s savedClock, m *proto.MaxRun) {
	c.began.Store(s.Began)
	c.lastCalled.Store(s.Called)
	c.written, c.unread = s.Called, s.Unread
	c.max.Store(m)
}

// begin has a run of at most m begin.
func (c *runClock) begin(now time.Time, m *proto.MaxRun) {
	s := savedClock{Unread: c.unread}
	if m != nil {
		s.Began = now.UnixNano()
	}
	c.take(s, m)
}

// ends is when the run is over unless a call comes, zero for never.
func (c *runClock) ends() time.Time {
	m := c.max.Load()
	if m == nil {
		return time.Time{}
	}
	began := c.began.Load()
	end := max(began, c.lastCalled.Load()) + int64(m.StartSec)*int64(time.Second)
	return time.Unix(0, min(end, began+int64(m.MostSec)*int64(time.Second)))
}

// called notes a call from outside.
func (e *entry) called() { e.clock.lastCalled.Store(time.Now().UnixNano()) }

func (e *entry) runEndsAt() *time.Time {
	end := e.clock.ends()
	if end.IsZero() || e.state.get() != proto.StateRunning {
		return nil
	}
	end = end.UTC()
	return &end
}

// beginRun is for a sandbox that has just woken. Caller holds e.op.
func (n *Node) beginRun(e *entry) {
	was := e.clock.unread
	e.clock.unread = false
	e.clock.begin(time.Now(), e.guard.MaxRun)
	if was || e.guard.MaxRun != nil {
		n.saveClock(e)
	}
	if e.guard.CPU != nil {
		_ = n.limitVM(e, time.Now()) // a VM that booted has all of its vCPUs; watchCPUs tries again
	}
}

// goOn is ensureRunning for a sandbox that slept only because the node had to:
// its run goes on, and its owner needs no leave to start it. Caller holds e.op.
func (n *Node) goOn(ctx context.Context, e *entry) error {
	clock := e.clock.saved()
	e.goesOn = true
	err := n.ensureRunning(ctx, e)
	e.goesOn = false
	if err == nil && e.guard.MaxRun != nil {
		clock.Unread = false
		e.clock.take(clock, e.guard.MaxRun)
		n.saveClock(e)
	}
	return err
}

func (n *Node) saveClock(e *entry) {
	if err := n.saveGuard(e); err != nil {
		n.log.Warn("the next start of the node will not know how long a sandbox has run", "sandbox", e.id, "err", err)
	}
}

// endRun pauses e if it has run for as long as it may, and reports whether the
// reaper is done with it. Caller holds e.op.
func (n *Node) endRun(ctx context.Context, e *entry, now time.Time) bool {
	end := e.clock.ends()
	if end.IsZero() {
		return false
	}
	if now.Before(end) {
		if time.Duration(e.clock.lastCalled.Load()-e.clock.written) > clockSaved {
			n.saveClock(e)
		}
		return false
	}
	n.interruptRun(ctx, e, now)
	e.conns.cut()
	n.askOlder(MsgCut, e.id)
	n.trimForPause(ctx, e)
	if err := n.pauseLocked(ctx, e); err != nil {
		if len(e.auth) == 0 || now.Sub(end) < unreadAfter {
			n.log.WarnContext(ctx, "a sandbox that ran for as long as it may is not paused, will retry", "sandbox", e.id, "err", err)
			return true
		}
		// Whoever has the sandbox decides what it answers, but not how long it runs.
		n.log.WarnContext(ctx, "a sandbox is paused with its agent sessions unread, and stays in memory", "sandbox", e.id, "err", err)
		e.clock.unread = true
		n.saveClock(e)
		pctx, cancel := detach(ctx)
		defer cancel()
		if err := n.pauseVM(pctx, e); err != nil {
			n.log.ErrorContext(ctx, "a sandbox that ran for as long as it may still runs", "sandbox", e.id, "err", err)
			return true
		}
	}
	e.setPausedBy(proto.PausedByMaxRun)
	n.keep(e)
	n.tell(ctx, e, proto.EventSandboxPaused, proto.PausedByMaxRun)
	n.log.InfoContext(ctx, "paused after its longest time", "sandbox", e.id)
	return true
}

// interruptRun stops the command that e was made to run, if it still runs:
// nobody would call the sandbox to have it go on. Caller holds e.op.
func (n *Node) interruptRun(ctx context.Context, e *entry, now time.Time) {
	r := e.run.shown.Load()
	if r == nil || r.State != proto.RunRunning {
		return
	}
	if n.lookAtRun(ctx, e) == nil {
		if r = e.run.shown.Load(); r.State != proto.RunRunning {
			return // it was done
		}
	}
	kctx, cancel := context.WithTimeout(ctx, killTimeout)
	defer cancel()
	if err := e.guestCli.Kill(kctx, r.PID); err != nil {
		n.log.WarnContext(ctx, "the command of a sandbox that ran for as long as it may is not stopped", "sandbox", e.id, "err", err)
	}
	next := *r
	at := now.UTC()
	next.State, next.ExitedAt = proto.RunInterrupted, &at
	next.Reason, next.Error = proto.RunMaxRun, "the sandbox ran for as long as its owner may have it run"
	n.runIs(ctx, e, next, at)
}

// ---- open connections ----

// openConns are those that end with the run: whoever has one must connect again
// for the sandbox to wake.
type openConns struct {
	mu   sync.Mutex
	cuts map[*context.CancelFunc]bool
}

func (o *openConns) add(cut context.CancelFunc) (done func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cuts == nil {
		o.cuts = map[*context.CancelFunc]bool{}
	}
	key := &cut
	o.cuts[key] = true
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.cuts, key)
	}
}

func (o *openConns) cut() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for f := range o.cuts {
		(*f)()
	}
}

// cutWithRun reports whether a call to the guest is one that ends with the run.
// An exec isn't: that would kill the command.
func cutWithRun(r *http.Request) bool {
	path := r.PathValue("path")
	return r.Method == http.MethodGet || path == "v1/pty" || strings.HasPrefix(path, "v1/tcp/") || path == "v1/files/archive"
}

// whileOpen is r, which ends with the run if cut says so.
func (e *entry) whileOpen(r *http.Request, cut bool) (*http.Request, func()) {
	if !cut {
		return r, func() {}
	}
	ctx, cancel := context.WithCancel(r.Context())
	remove := e.conns.add(cancel)
	return r.WithContext(ctx), func() { remove(); cancel() }
}

// ---- what a client sends ----

// noteInput has what the client sends with r count as calls of e, also through a
// terminal or a tunnel, once w is taken over for that.
func noteInput(w http.ResponseWriter, r *http.Request, e *entry) http.ResponseWriter {
	if r.Body != nil && r.ContentLength != 0 {
		r.Body = inputBody{r.Body, e}
	}
	return inputWriter{w, e}
}

type inputBody struct {
	io.ReadCloser
	e *entry
}

func (b inputBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.e.called()
	}
	return n, err
}

type inputWriter struct {
	http.ResponseWriter
	e *entry
}

func (w inputWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w inputWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &inputConn{Conn: c, called: w.e.called}, rw, nil
}

// inputConn reads along for the frames of ptywire.
type inputConn struct {
	net.Conn
	called func()
	head   []byte // of the next frame, as far as it is here
	left   int    // of the payload of the last one
}

func (c *inputConn) NetConn() net.Conn { return c.Conn }

func (c *inputConn) CloseWrite() error { return closeWrite(c.Conn) }

func (c *inputConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.saw(p[:n])
	return n, err
}

func (c *inputConn) saw(p []byte) {
	for len(p) > 0 {
		if c.left > 0 {
			n := min(c.left, len(p))
			c.left, p = c.left-n, p[n:]
			continue
		}
		n := min(ptywire.HeaderSize-len(c.head), len(p))
		c.head, p = append(c.head, p[:n]...), p[n:]
		if len(c.head) < ptywire.HeaderSize {
			return
		}
		var kind byte
		kind, c.left = ptywire.Header(c.head)
		c.head = c.head[:0]
		// The gateway answers those of the guest with a pong, without the client.
		if kind != ptywire.TCPPong {
			c.called()
		}
	}
}

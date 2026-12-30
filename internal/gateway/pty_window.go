package gateway

import (
	"encoding/binary"
	"io"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/ws"
)

const (
	// ptyAhead is how much output may wait in the buffers between here and a
	// client, as the time the client takes to read it. All of it is shown before
	// what comes after a Ctrl-C.
	ptyAhead = 100 * time.Millisecond
	// ptyLeast is how much output may be on its way at any speed.
	ptyLeast = 128 << 10
	// ptyMark is after how much output a client is asked how far it is.
	ptyMark = 32 << 10
	// ptyPaste is an input that nobody types, and ptyPasting for how long after
	// one more of it may come.
	ptyPaste   = 256
	ptyPasting = time.Second
)

var (
	// ptyDeaf is how long a client that answered before is waited for. Then it
	// gets output without a limit, until it answers again.
	ptyDeaf = 3 * time.Second
	// ptyLast is the same for the answers to the last pings.
	ptyLast = 3 * ptyPing
)

// ptyWindow writes output to a client no faster than the client reads it. On a
// slow link the sockets would otherwise take some MiB. Pings tell how far it
// is, through any proxy: a client answers them in their place among the
// messages. One that never does has no limit.
type ptyWindow struct {
	c    *ws.Conn
	gone chan struct{} // closed once nothing more comes from the client
	wake chan struct{} // has a value after something below changed

	mu         sync.Mutex
	sent, read int64         // bytes of output
	asked      int64         // sent, at the last ping
	pings      []ptyPinged   // without an answer yet
	limit      int64         // of sent-read; 0: none
	trip       time.Duration // the shortest between a ping and its answer; 0: no answer yet
	held       time.Time     // when output first had to wait since the last answer
	busy       bool          // the guest is being given input
	pasted     time.Time     // the last ptyPaste
}

type ptyPinged struct {
	at         time.Time
	sent, read int64
}

// newPTYWindow is called before the first Read of c.
func newPTYWindow(c *ws.Conn) *ptyWindow {
	w := &ptyWindow{c: c, gone: make(chan struct{}), wake: make(chan struct{}, 1)}
	c.OnPong = w.pong
	return w
}

func (w *ptyWindow) changed() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *ptyWindow) pong(p []byte) {
	if len(p) != 8 {
		return // that of KeepAlive
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for n < len(w.pings) && uint64(w.pings[n].sent) <= binary.BigEndian.Uint64(p) {
		n++
	}
	if n == 0 {
		return
	}
	was := w.pings[n-1]
	w.pings = w.pings[n:]
	took := max(time.Since(was.at), 1)
	if w.trip == 0 || took < w.trip {
		w.trip = took
	}
	w.read, w.held = was.sent, time.Time{}
	// The client read that much in the time the answer took. The shortest one is
	// the link alone, with nothing waiting.
	speed := float64(was.sent-was.read) / float64(took)
	w.limit = max(ptyLeast, int64(speed*float64(w.trip+ptyAhead)))
	w.changed()
}

// ping asks the client how far it is.
func (w *ptyWindow) ping() error {
	w.mu.Lock()
	w.asked = w.sent
	w.pings = append(w.pings, ptyPinged{time.Now(), w.sent, w.read})
	p := binary.BigEndian.AppendUint64(nil, uint64(w.sent))
	w.mu.Unlock()
	return w.c.Ping(p)
}

// wait returns once ok, which is called with mu held, or the client is gone. It
// is false if output was held for so long without any answer, in this call and
// those before it.
func (w *ptyWindow) wait(long time.Duration, ok func() bool) bool {
	var t *time.Timer
	for {
		w.mu.Lock()
		if ok() {
			w.mu.Unlock()
			return true
		}
		if w.held.IsZero() {
			w.held = time.Now()
		}
		left, ask := long-time.Since(w.held), len(w.pings) == 0
		w.mu.Unlock()
		if left <= 0 {
			return false
		}
		if ask && w.ping() != nil {
			return true
		}
		if t == nil {
			t = time.NewTimer(left)
			defer t.Stop()
		} else {
			t.Reset(left)
		}
		select {
		case <-w.wake:
		case <-w.gone:
			return true
		case <-t.C:
		}
	}
}

// open says that output must not wait, with mu held. Answers come behind the
// client's input. While the guest doesn't take that, nobody reads them, and the
// command may be waiting for its output to leave. sp answers a ping before it
// reads on, and only once its own write is through: with a large input it could
// not, so then there are no pings either.
func (w *ptyWindow) open() bool {
	return w.busy || time.Since(w.pasted) < ptyPasting
}

// write sends one message, when the client is near enough. One goroutine calls it.
func (w *ptyWindow) write(b []byte) error {
	if !w.wait(ptyDeaf, func() bool { return w.limit == 0 || w.sent-w.read < w.limit || w.open() }) {
		w.mu.Lock()
		w.limit = 0
		w.mu.Unlock()
	}
	w.mu.Lock()
	w.sent += int64(len(b))
	ask := w.sent-w.asked >= ptyMark && (w.limit > 0 || len(w.pings) == 0) && !w.open()
	w.mu.Unlock()
	if err := w.c.Write(b); err != nil || !ask {
		return err
	}
	return w.ping()
}

// settle waits for the answers that are still to come. One that finds the
// connection closed resets it, and what the client has not read is lost.
func (w *ptyWindow) settle() {
	w.wait(ptyLast, func() bool { return w.trip == 0 || len(w.pings) == 0 })
}

// input is guest for what the client types.
func (w *ptyWindow) input(guest io.Writer) io.Writer { return ptyInput{w, guest} }

type ptyInput struct {
	w     *ptyWindow
	guest io.Writer
}

func (i ptyInput) Write(b []byte) (int, error) {
	i.w.typing(true, len(b))
	defer i.w.typing(false, len(b))
	return i.guest.Write(b)
}

func (w *ptyWindow) typing(busy bool, n int) {
	w.mu.Lock()
	w.busy = busy
	if n >= ptyPaste {
		w.pasted = time.Now()
	}
	w.mu.Unlock()
	w.changed()
}

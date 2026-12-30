package node

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// The node copies what the services of a running sandbox print into a log of its
// own (log_store.go). It has one request open at the guest, which answers once
// there is something. That holds no lock, isn't activity and wakes nothing.
//
// The guest may be hostile: an answer is bounded by guest.Client.MaxResponse, and
// how fast they are read by logPerSandbox and logPerNode. A program that prints
// faster loses the oldest of it inside the sandbox.

const (
	// logWait is how long the guest may let the node wait.
	logWait = time.Minute
	// logPause is between two answers, so that a program that prints all the
	// time doesn't cost a request for every line.
	logPause = 200 * time.Millisecond
	// lastLogTime bounds how long a pause or a delete waits for the last output,
	// and lastLogBytes how much of each process that is.
	lastLogTime  = 500 * time.Millisecond
	lastLogBytes = 256 << 10
	// A sandbox that still owes this much time for what was copied before has to
	// go without, and lastLogMost bounds all that is copied then.
	lastLogDebt = 4 * time.Second
	lastLogMost = 1 << 20
	// logEntryCost is what an entry counts for beside its bytes on the disk.
	logEntryCost = 512
	// maxLogCursor is more than a guest with thousands of processes needs.
	maxLogCursor = 128 << 10
	// maxLogSource bounds the name of what printed.
	maxLogSource   = 128
	pruneLogsEvery = time.Minute
)

// How many bytes a second are copied, and how many at once after a quiet time.
const (
	logPerSandbox, logBurst  = 256 << 10, 2 << 20
	logPerNode, logNodeBurst = 8 << 20, 32 << 20
)

// rate says how long to wait so that no more than so much a second goes through.
// Whoever comes first goes first.
type rate struct {
	mu   sync.Mutex
	free time.Time // when all that was taken has gone through
}

// take notes n bytes, and returns how long to wait before the next ones.
func (r *rate) take(n int, perSecond, burst int64, now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	full := time.Duration(burst) * time.Second / time.Duration(perSecond)
	if earliest := now.Add(-full); r.free.Before(earliest) {
		r.free = earliest
	}
	r.free = r.free.Add(time.Duration(n) * time.Second / time.Duration(perSecond))
	return max(r.free.Sub(now), 0)
}

// logTail is what copies the logs of one sandbox.
type logTail struct {
	rate rate
	// skip: what the guest has printed until it takes its place isn't wanted.
	skip bool

	mu     sync.Mutex
	cancel context.CancelFunc // nil while nothing copies
	done   chan struct{}
}

func (t *logTail) start(run func(context.Context)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.cancel, t.done = cancel, done
	go func() {
		defer close(done)
		run(ctx)
	}()
}

// stop ends it and waits until it has: at most for a write to the disk.
func (t *logTail) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil {
		t.cancel()
		<-t.done
		t.cancel = nil
	}
}

func (n *Node) openLogs() {
	if n.records == nil || n.records.lock == nil { // or another node's
		return
	}
	n.logs = newLogStore(n.cfg.StateDir, max(n.cfg.LogSize, MinLogSize), n.cfg.LogRetention, n.records.key, n.log)
	n.logs.off = n.records.err != nil || n.cfg.LogSize <= 0
}

// copiesLogs: otherwise the node only deletes the logs that it has.
func (n *Node) copiesLogs() bool { return n.logs != nil && !n.logs.off }

func (n *Node) findLogs() {
	switch {
	case n.logs == nil:
		return
	case n.cfg.LogSize <= 0:
		n.logs.forget()
		return
	case n.logs.off:
		n.logs.findGone()
		n.logs.prune(time.Now())
		return
	}
	n.logs.find(func(id string) bool {
		if _, ok := n.get(id); !ok {
			return false
		}
		if err := n.logs.of(id, true).restart(false); err != nil {
			n.log.Warn("the log of a sandbox can't be read", "sandbox", id, "err", err)
		}
		return true
	})
	n.logs.prune(time.Now())
}

func (n *Node) pruneLogs() {
	if n.logs == nil {
		return
	}
	now := time.Now()
	n.logs.mu.Lock()
	due := now.Sub(n.logs.pruned).Abs() >= pruneLogsEvery
	if due {
		n.logs.pruned = now
	}
	n.logs.mu.Unlock()
	if due {
		n.logs.prune(now)
	}
}

// logsMoved is told of each state of e. Only an entry that stands for a sandbox
// ever gets one: the stand-ins of a rebuild have none.
func (n *Node) logsMoved(e *entry, state string) {
	if n.logs == nil {
		return
	}
	switch state {
	case proto.StateRunning:
		n.followLogs(e)
	case proto.StateCreating:
	case proto.StateDestroyed:
		e.logs.stop()
		n.logs.gone(e.id, time.Now())
	default:
		e.logs.stop()
	}
}

// followLogs copies what e prints from now on, if it runs.
func (n *Node) followLogs(e *entry) {
	if !n.copiesLogs() || e.state.get() != proto.StateRunning {
		return
	}
	e.logs.start(func(ctx context.Context) { n.copyLogs(ctx, e) })
}

// newConns has the next calls to e's guest make new connections. A snapshot of a
// running VM ends the ones it had, which the host may not notice: the request that
// waits for output would wait in vain. Caller holds e.op.
func (n *Node) newConns(e *entry) {
	e.guestRT.CloseIdleConnections()
	if n.copiesLogs() && e.state.get() == proto.StateRunning {
		e.logs.stop()
		n.followLogs(e)
	}
}

func (n *Node) copyLogs(ctx context.Context, e *entry) {
	l := n.logs.of(e.id, true)
	if l == nil {
		return
	}
	if err := l.restart(false); err != nil {
		n.log.Warn("the log of a sandbox can't be read", "sandbox", e.id, "err", err)
	}
	// What was copied before a pause is still to be paid for.
	wait := func(charge int) time.Duration {
		now := time.Now()
		return max(e.logs.rate.take(charge, logPerSandbox, logBurst, now), n.logRate.take(charge, logPerNode, logNodeBurst, now))
	}
	sleepCtx(ctx, wait(0))
	const least, most = time.Second, time.Minute
	pause, failed := least, 0
	for ctx.Err() == nil {
		charge, more, err := n.copyOnce(ctx, e, l, proto.GuestLogsRequest{WaitMs: int(logWait.Milliseconds())})
		var se *guest.StatusError
		switch {
		case ctx.Err() != nil:
			wait(charge)
			return
		case errors.As(err, &se) && se.Code == http.StatusNotFound:
			return // its agent is from before the logs
		case err != nil:
			// A snapshot breaks the connection, which the next try mends. When it
			// goes on, as with a full disk, to say so once is enough.
			if failed++; failed == 3 {
				n.log.Warn("the output of a sandbox is not copied, will retry", "sandbox", e.id, "err", err)
			}
			sleepCtx(ctx, max(pause, wait(charge)))
			pause = min(2*pause, most)
			continue
		}
		pause, failed = least, 0
		if charge == 0 && !more {
			// Also when the guest answers at once although it was to wait.
			sleepCtx(ctx, logPause)
			continue
		}
		sleepCtx(ctx, max(logPause, wait(charge)))
	}
}

// copyOnce copies one answer of the guest, and returns what it counts for: the bytes
// that came or, if that is more, those that went to the disk, and each entry.
func (n *Node) copyOnce(ctx context.Context, e *entry, l *sandboxLog, req proto.GuestLogsRequest) (charge int, more bool, err error) {
	if req.After, req.Skip, err = l.from(); err != nil {
		return 0, false, err
	}
	rctx, cancel := context.WithTimeout(ctx, time.Duration(req.WaitMs)*time.Millisecond+10*time.Second)
	defer cancel()
	res, err := e.guestCli.ReadLogs(rctx, req)
	if err != nil {
		return 0, false, err
	}
	if len(res.Cursor) > maxLogCursor || len(res.Parts) > proto.MaxGuestLogParts {
		return 0, false, errors.New("the guest's answer makes no sense")
	}
	var entries []proto.LogEntry
	now := time.Now().UTC()
	for _, p := range res.Parts {
		charge += len(p.Data)
		entries = append(entries, logEntries(p, now)...)
	}
	size, err := l.append(entries, res.Cursor)
	return max(charge, int(size)) + len(entries)*logEntryCost, res.More, err
}

// logEntries is what the log gets of a part. The text is as the program printed
// it, but for what isn't UTF-8.
func logEntries(p proto.GuestLogPart, now time.Time) []proto.LogEntry {
	e := proto.LogEntry{Time: now, Source: cleanSource(p.Source), PID: max(p.PID, 0), Lost: max(p.Lost, 0)}
	var out []proto.LogEntry
	for text := strings.ToValidUTF8(string(p.Data), "\ufffd"); text != ""; {
		cut := len(text)
		if cut > maxLogText {
			if cut = strings.LastIndexByte(text[:maxLogText], '\n') + 1; cut == 0 {
				for cut = maxLogText; !utf8.RuneStart(text[cut]); cut-- {
				}
			}
		}
		e.Text, text = text[:cut], text[cut:]
		out = append(out, e)
		e.Lost = 0
	}
	return out
}

func cleanSource(s string) string {
	s = strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) || c == unicode.ReplacementChar {
			return '?'
		}
		return c
	}, s[:min(len(s), 4*maxLogSource)])
	r := []rune(s)
	return string(r[:min(len(r), maxLogSource)])
}

// lastLogs copies what e printed until now, before it is paused or goes, and
// stops following it. That is bounded in bytes too, or a client that pauses and
// resumes all the time would get around the limit. A guest that doesn't answer holds that up for a moment only.
// If e runs on after all, the caller has to call followLogs. Caller holds e.op.
func (n *Node) lastLogs(ctx context.Context, e *entry) {
	if !n.copiesLogs() {
		return
	}
	e.logs.stop() // with its request, which a snapshot would find open
	if e.state.get() != proto.StateRunning {
		return
	}
	if _, ended := n.exited(e.vm()); ended {
		return
	}
	if e.logs.rate.take(0, logPerSandbox, logBurst, time.Now()) > lastLogDebt {
		return
	}
	l := n.logs.of(e.id, true)
	if l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lastLogTime)
	defer cancel()
	total := 0
	for more := true; more && total < lastLogMost; {
		var err error
		var charge int
		charge, more, err = n.copyOnce(ctx, e, l, proto.GuestLogsRequest{Behind: lastLogBytes})
		now := time.Now()
		e.logs.rate.take(charge, logPerSandbox, logBurst, now)
		n.logRate.take(charge, logPerNode, logNodeBurst, now)
		if err != nil {
			n.log.Debug("the last output of a sandbox is not copied", "sandbox", e.id, "err", err)
			return
		}
		total += charge
	}
}

// skipLogs leaves out what the guest that comes next in e has printed already.
func (n *Node) skipLogs(e *entry) {
	if !n.copiesLogs() {
		return
	}
	if l := n.logs.of(e.id, true); l != nil {
		if err := l.restart(true); err != nil {
			n.log.Warn("the log of a sandbox may get older output again", "sandbox", e.id, "err", err)
		}
	}
}

const errLogsOff = conflictError("the node of this sandbox keeps no logs: it runs with --sandbox-log-size=0, or without a data directory that stays")

// Logs returns at most limit entries of the log of a sandbox: those after a
// cursor, or the newest ones. The sandbox may be asleep, or gone.
func (n *Node) Logs(id string, after uint64, limit int) (*proto.LogPage, error) {
	if !n.copiesLogs() {
		return nil, errLogsOff
	}
	if l := n.logs.of(id, false); l != nil {
		return l.read(after, limit)
	}
	if _, ok := n.get(id); !ok {
		return nil, runtime.ErrNotFound
	}
	return &proto.LogPage{Entries: []proto.LogEntry{}, Cursor: "0"}, nil // it printed nothing yet
}

// ClearLogs deletes what is kept of the log of a sandbox, which may be gone.
func (n *Node) ClearLogs(id string) error {
	_, here := n.get(id)
	if n.logs == nil {
		return nil
	}
	if !here && n.logs.of(id, false) == nil {
		return runtime.ErrNotFound
	}
	return n.logs.clear(id)
}

func (n *Node) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if err := n.ClearLogs(r.PathValue("id")); err != nil {
		n.reply(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (n *Node) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, limit := uint64(noCursor), proto.DefaultLogEntries
	var err error
	if v := q.Get("after"); v != "" {
		if after, err = strconv.ParseUint(v, 10, 63); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("bad after"))
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > proto.MaxLogEntries {
			writeErr(w, http.StatusBadRequest, errors.New("bad limit"))
			return
		}
	}
	page, err := n.Logs(r.PathValue("id"), after, limit)
	n.reply(w, r, page, err)
}

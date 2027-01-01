package node

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// The node remembers what ran in a sandbox through exec, and the end of what
// it printed, by reading along with the answer of the guest. Whoever asks for
// it doesn't touch the sandbox: a paused or hibernated one stays as it is.
//
// All of it is bounded, whatever the guest answers, which may be hostile. While
// a sandbox is hibernated, or its node is stopped, its history is in a file,
// encrypted like its records and with the same key:
//
//	<StateDir>/history/<id>.rec
//
// A node that crashes loses what came after the last of these. A fork starts
// with an empty history.
const (
	maxExecRuns   = 100       // of one sandbox; the oldest go first
	maxExecOutput = 32 << 10  // of one stream of one command: its end
	maxExecOutAll = 1 << 20   // of all the commands of a sandbox
	maxExecCmd    = 4 << 10   // of a command, as recorded
	maxExecError  = 1 << 10   // of the reason it failed
	maxExecBody   = 1<<20 + 1 // of a request; the guest refuses a longer one
)

const (
	historyDirName = "history"
	historyHeader  = "Safepit exec history v1\n"
)

// execHistory is that of one sandbox. Its lock may be taken with entry.op held,
// never the other way around.
type execHistory struct {
	mu   sync.Mutex
	runs []*execRun // the oldest first
	// saved: they are only in the file.
	saved bool
	// elsewhere are the commands that go on in the process that handed over, and
	// ended is told of each that ends, once this one has (handover.go).
	elsewhere []string
	ended     func(proto.ExecOutput)
}

// execRun is one command. Guarded by the lock of its history.
type execRun struct {
	rec            proto.ExecRecord
	stdout, stderr tail
}

func (r *execRun) record() proto.ExecRecord {
	rec := r.rec
	if rec.State == proto.ExecRunning {
		rec.DurationMs = time.Since(rec.StartedAt).Milliseconds()
	}
	rec.Truncated = rec.Truncated || r.stdout.cut() || r.stderr.cut()
	return rec
}

func (r *execRun) output() proto.ExecOutput {
	return proto.ExecOutput{ExecRecord: r.record(), Stdout: r.stdout.String(), Stderr: r.stderr.String()}
}

// trim drops the oldest commands, and the oldest output, over the limits. Call
// with mu held.
func (h *execHistory) trim() {
	if over := len(h.runs) - maxExecRuns; over > 0 {
		h.runs = slices.Delete(h.runs, 0, over)
	}
	total := 0
	for _, r := range slices.Backward(h.runs) {
		size := r.stdout.size() + r.stderr.size()
		if total += size; total > maxExecOutAll && size > 0 {
			r.stdout, r.stderr = tail{max: maxExecOutput}, tail{max: maxExecOutput}
			r.rec.Truncated = true
		}
	}
}

// tail keeps the last max bytes of what is written to it.
type tail struct {
	max   int
	buf   []byte
	total int64
}

func (t *tail) Write(p []byte) (int, error) {
	n := len(p)
	t.total += int64(n)
	if n >= t.max {
		t.buf = append(t.buf[:0], p[n-t.max:]...)
		return n, nil
	}
	if len(t.buf)+n > 2*t.max {
		t.buf = append(t.buf[:0], t.last()...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *tail) last() []byte { return t.buf[max(0, len(t.buf)-t.max):] }
func (t *tail) size() int    { return min(len(t.buf), t.max) }
func (t *tail) cut() bool    { return t.total > int64(t.max) }

// pack gives back the memory that nothing more will be written to.
func (t *tail) pack() { t.buf = bytes.Clone(t.last()) }

// String doesn't begin inside a character.
func (t *tail) String() string {
	b := t.last()
	if t.cut() {
		for i := 0; i < utf8.UTFMax && i < len(b); i++ {
			if utf8.RuneStart(b[i]) {
				b = b[i:]
				break
			}
		}
	}
	return strings.ToValidUTF8(string(b), "\ufffd")
}

// ---- Recording ----

// recorder follows one exec. A nil one records nothing.
type recorder struct {
	h     *execHistory
	run   *execRun
	start time.Time
	scan  func([]byte)
	// ended, set by scan, says that the answer had everything.
	ended bool
	done  bool
	span  *telemetry.Span // of the request, nil when it isn't sent
}

// execBody reads the request of an exec to be recorded, and leaves r as it was.
// It is called before the sandbox is locked: the caller may send it slowly.
func execBody(r *http.Request) []byte {
	if r.Method != http.MethodPost || r.PathValue("path") != "v1/exec" || r.Body == nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxExecBody))
	rest := io.Reader(r.Body)
	if err != nil {
		rest = failedReader{err}
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b), rest), r.Body}
	if err != nil || len(b) == maxExecBody {
		return nil // the guest won't run it
	}
	return b
}

type failedReader struct{ err error }

func (f failedReader) Read([]byte) (int, error) { return 0, f.err }

// recordExec begins the record of an exec that goes to the guest now.
func (n *Node) recordExec(e *entry, body []byte, by *proto.ExecBy) *recorder {
	var req proto.ExecRequest
	if body == nil || json.Unmarshal(body, &req) != nil || len(req.Cmd) == 0 && req.Shell == "" {
		return nil // the guest refuses it
	}
	now := time.Now()
	rec := proto.ExecRecord{ID: newExecID(), Background: req.Background, State: proto.ExecRunning, StartedAt: now.UTC().Round(0), By: by}
	room := maxExecCmd
	keep := func(s string) string {
		if len(s) > room {
			rec.CmdTruncated = true
			for s = s[:room]; len(s) > 0; s = s[:len(s)-1] {
				if r, size := utf8.DecodeLastRuneInString(s); r != utf8.RuneError || size > 1 {
					break // not in the middle of a character
				}
			}
		}
		room -= len(s)
		return strings.Clone(s)
	}
	if req.Shell != "" {
		rec.Shell = keep(req.Shell)
	} else {
		for i, a := range req.Cmd {
			if room == 0 || i == maxExecCmd/16 {
				rec.CmdTruncated = true
				break
			}
			rec.Cmd = append(rec.Cmd, keep(a))
		}
	}
	room = max(room, 256)
	cut := rec.CmdTruncated
	rec.Cwd, rec.User = keep(req.Cwd), keep(req.User)
	rec.CmdTruncated = cut
	run := &execRun{rec: rec, stdout: tail{max: maxExecOutput}, stderr: tail{max: maxExecOutput}}

	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.saved {
		runs, err := n.readHistory(e.id)
		if err != nil {
			n.log.Warn("the exec history of a sandbox is lost", "sandbox", e.id, "err", err)
		}
		h.runs, h.saved = runs, false
	}
	h.runs = append(h.runs, run)
	h.trim()
	return &recorder{h: h, run: run, start: now}
}

func newExecID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "ex_" + hex.EncodeToString(b)
}

// answer reads along with what the guest answered.
func (r *recorder) answer(resp *http.Response) {
	if r == nil {
		return
	}
	if resp.StatusCode != http.StatusOK { // refused: nothing ran
		r.forget()
		return
	}
	resp.Header.Set(proto.HeaderExecID, r.run.rec.ID)
	if ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); ct == "text/event-stream" {
		r.scan = r.scanEvents()
	} else {
		r.scan = r.scanResult()
	}
	resp.Body = &recordedBody{ReadCloser: resp.Body, r: r}
}

// background ends the record of a command that the node itself started.
func (r *recorder) background(pid int) {
	if r == nil {
		return
	}
	r.h.mu.Lock()
	r.run.rec.PID, r.ended = pid, true
	r.h.mu.Unlock()
	r.finish()
}

func (r *recorder) forget() {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	r.done = true
	r.h.runs = slices.DeleteFunc(r.h.runs, func(x *execRun) bool { return x == r.run })
}

type recordedBody struct {
	io.ReadCloser
	r *recorder
}

func (b *recordedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.r.h.mu.Lock()
		if !b.r.done {
			b.r.scan(p[:n])
		}
		b.r.h.mu.Unlock()
	}
	if err != nil {
		b.r.finish()
	}
	return n, err
}

func (b *recordedBody) Close() error {
	b.r.finish()
	return b.ReadCloser.Close()
}

// finish ends the record, once.
func (r *recorder) finish() {
	if r == nil {
		return
	}
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	rec := &r.run.rec
	if rec.DurationMs <= 0 {
		rec.DurationMs = time.Since(r.start).Milliseconds()
	}
	switch {
	case !r.ended:
		rec.State, rec.ExitCode = proto.ExecInterrupted, nil
	case rec.Background && rec.PID > 0: // what it printed so far, if anything, stays
		rec.State, rec.ExitCode = proto.ExecBackground, nil
	default:
		rec.State = proto.ExecExited
		if rec.ExitCode == nil {
			rec.ExitCode = new(int)
		}
	}
	r.tracedEnd()
	r.run.stdout.pack()
	r.run.stderr.pack()
	if r.h.ended != nil {
		r.h.ended(r.run.output())
	}
	r.h.trim()
}

// scanResult reads a proto.ExecResult.
func (r *recorder) scanResult() func([]byte) {
	rec := &r.run.rec
	reason := tail{max: maxExecError}
	s := &objScan{
		str: map[string]*tail{"stdout": &r.run.stdout, "stderr": &r.run.stderr, "error": &reason},
		lit: func(key, v string) {
			switch key {
			case "exit_code":
				rec.ExitCode = atoi(v)
			case "pid":
				rec.PID = max(0, *atoi(v))
			case "duration_ms":
				rec.DurationMs = max(0, int64(*atoi(v)))
			case "timed_out":
				rec.TimedOut = v == "true"
			case "oom_killed":
				rec.OOMKilled = v == "true"
			case "oom_kills":
				rec.OOMKills = max(0, *atoi(v))
			case "running": // past its wait_ms: it goes on as a background process
				rec.Background = rec.Background || v == "true"
			case "truncated":
				rec.Truncated = rec.Truncated || v == "true"
			}
		},
	}
	s.end = func() { r.ended, rec.Error = true, reason.String() }
	return s.scan
}

// atoi is 0 for what isn't a number.
func atoi(s string) *int {
	n := 0
	_, _ = fmt.Sscanf(s, "%d", &n)
	return &n
}

// scanEvents reads a stream of proto.ExecEvent, one in each "data:" line.
func (r *recorder) scanEvents() func([]byte) {
	rec := &r.run.rec
	kind, data := tail{max: 16}, tail{max: maxExecOutput}
	var code *int
	var oom bool
	var kills int
	s := &objScan{
		str: map[string]*tail{"type": &kind, "data": &data},
		lit: func(key, v string) {
			switch key {
			case "exit_code":
				code = atoi(v)
			case "oom_killed":
				oom = v == "true"
			case "oom_kills":
				kills = max(0, *atoi(v))
			}
		},
	}
	s.end = func() {
		into := func(t *tail) {
			t.Write(data.last())
			t.total += data.total - int64(data.size())
		}
		switch kind.String() {
		case "stdout":
			into(&r.run.stdout)
		case "stderr":
			into(&r.run.stderr)
		case "error":
			reason := tail{max: maxExecError}
			reason.Write(data.last())
			rec.Error = reason.String()
			rec.TimedOut = rec.Error == "timed out"
		case "exit":
			r.ended, rec.ExitCode, rec.OOMKilled, rec.OOMKills = true, code, oom, kills
		}
	}
	const field = "data:"
	at := 0 // how much of field the line had so far; -1 when it is another one
	return func(p []byte) {
		for len(p) > 0 {
			if at >= 0 && at < len(field) {
				switch c := p[0]; c {
				case '\n':
					at = 0
				case field[at]:
					if at++; at == len(field) {
						s.reset()
						kind.buf, kind.total, data.buf, data.total = kind.buf[:0], 0, data.buf[:0], 0
						code, oom, kills = nil, false, 0
					}
				default:
					at = -1
				}
				p = p[1:]
				continue
			}
			line, rest, ended := bytes.Cut(p, []byte("\n"))
			if at == len(field) {
				s.scan(line)
			}
			if p = rest; ended {
				at = 0
			}
		}
	}
}

// objScan reads one JSON object in pieces, without holding it: the strings
// that somebody wants go where they belong as they come, and what is in other
// objects and arrays is skipped. It takes what isn't JSON for whatever it looks
// like, or for nothing.
type objScan struct {
	str map[string]*tail
	lit func(key, value string) // numbers, true, false, null
	end func()                  // after the object

	state   scanState
	depth   int
	key     []byte
	val     []byte
	hex     int
	r, high rune
	esc     bool
	to      *tail
}

type scanState byte

const (
	scanStart scanState = iota
	scanBetween
	scanKey
	scanColon
	scanValue
	scanString
	scanEscape
	scanHex
	scanLiteral
	scanNested
	scanNestedString
	scanOver
)

func (s *objScan) reset() { s.state = scanStart }

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func (s *objScan) scan(p []byte) {
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch s.state {
		case scanOver:
			return
		case scanStart:
			if c == '{' {
				s.state = scanBetween
			} else if !isSpace(c) {
				s.state = scanOver
			}
		case scanBetween:
			switch c {
			case '"':
				s.state, s.key, s.esc = scanKey, s.key[:0], false
			case '}':
				s.over()
			}
		case scanKey:
			switch {
			case s.esc:
				s.esc = false
			case c == '\\':
				s.esc = true
			case c == '"':
				s.state = scanColon
			case len(s.key) < 32:
				s.key = append(s.key, c)
			}
		case scanColon:
			if c == ':' {
				s.state = scanValue
			}
		case scanValue:
			switch {
			case isSpace(c):
			case c == '"':
				s.state, s.high, s.to = scanString, 0, s.str[string(s.key)]
			case c == '{' || c == '[':
				s.state, s.depth = scanNested, 1
			default:
				s.state, s.val = scanLiteral, append(s.val[:0], c)
			}
		case scanString:
			n := bytes.IndexAny(p[i:], `"\`)
			if n < 0 {
				n = len(p) - i
			}
			if n > 0 {
				s.put(p[i : i+n])
				i += n - 1
				continue
			}
			if c == '"' {
				s.put(nil)
				s.state = scanBetween
			} else {
				s.state = scanEscape
			}
		case scanEscape:
			s.state = scanString
			switch c {
			case 'u':
				s.state, s.hex, s.r = scanHex, 0, 0
			case 'n':
				c = '\n'
			case 't':
				c = '\t'
			case 'r':
				c = '\r'
			case 'b':
				c = '\b'
			case 'f':
				c = '\f'
			}
			if s.state == scanString {
				s.put([]byte{c})
			}
		case scanHex:
			s.r = s.r<<4 | hexDigit(c)
			if s.hex++; s.hex == 4 {
				s.state = scanString
				s.putRune(s.r)
			}
		case scanLiteral:
			switch {
			case c == ',' || c == '}' || isSpace(c):
				s.lit(string(s.key), string(s.val))
				s.state = scanBetween
				if c == '}' {
					s.over()
				}
			case len(s.val) < 32:
				s.val = append(s.val, c)
			}
		case scanNested:
			switch c {
			case '"':
				s.state, s.esc = scanNestedString, false
			case '{', '[':
				s.depth++
			case '}', ']':
				if s.depth--; s.depth == 0 {
					s.state = scanBetween
				}
			}
		case scanNestedString:
			switch {
			case s.esc:
				s.esc = false
			case c == '\\':
				s.esc = true
			case c == '"':
				s.state = scanNested
			}
		}
	}
}

func (s *objScan) over() {
	s.state = scanOver
	s.end()
}

func hexDigit(c byte) rune {
	switch {
	case c >= '0' && c <= '9':
		return rune(c - '0')
	case c|0x20 >= 'a' && c|0x20 <= 'f':
		return rune(c|0x20-'a') + 10
	}
	return 0
}

// put adds to the string, after the first half of a character that got no
// second one.
func (s *objScan) put(b []byte) {
	if s.to == nil {
		return
	}
	if s.high != 0 {
		s.high = 0
		s.to.Write([]byte("\ufffd"))
	}
	if len(b) > 0 {
		s.to.Write(b)
	}
}

func (s *objScan) putRune(r rune) {
	switch {
	case s.high != 0 && r >= 0xdc00 && r < 0xe000:
		r = 0x10000 + (s.high-0xd800)<<10 + (r - 0xdc00)
		s.high = 0
	case r >= 0xd800 && r < 0xdc00:
		s.put(nil)
		s.high = r
		return
	}
	s.put(utf8.AppendRune(nil, r)) // U+FFFD for half a character
}

// ---- Reading ----

var errNoExec = publicNotFound("the history of the sandbox has no such exec: it keeps the newest " + fmt.Sprint(maxExecRuns))

// publicNotFound is a 404 with a text of its own.
type publicNotFound string

func (e publicNotFound) Error() string { return string(e) }

// look calls f with the commands of a sandbox, the oldest first. It neither
// waits for what happens to the sandbox nor counts as activity.
func (n *Node) look(id string, f func([]*execRun)) error {
	if err := n.gone(id); err != nil {
		return err
	}
	e, ok := n.get(id)
	if !ok {
		return n.notHere()
	}
	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	runs := h.runs
	if h.saved {
		var err error
		if runs, err = n.readHistory(id); err != nil {
			return err
		}
	}
	f(runs)
	return nil
}

// ExecHistory returns what ran in a sandbox through exec, the newest first.
func (n *Node) ExecHistory(id string) ([]proto.ExecRecord, error) {
	list := []proto.ExecRecord{}
	err := n.look(id, func(runs []*execRun) {
		for _, r := range slices.Backward(runs) {
			list = append(list, r.record())
		}
	})
	return list, err
}

// ExecOutput returns the end of what one command printed, so far if it runs.
func (n *Node) ExecOutput(id, exec string) (*proto.ExecOutput, error) {
	var out *proto.ExecOutput
	err := n.look(id, func(runs []*execRun) {
		if i := slices.IndexFunc(runs, func(r *execRun) bool { return r.rec.ID == exec }); i >= 0 {
			o := runs[i].output()
			out = &o
		}
	})
	if err == nil && out == nil {
		err = errNoExec
	}
	return out, err
}

func (n *Node) handleExecHistory(w http.ResponseWriter, r *http.Request) {
	list, err := n.ExecHistory(r.PathValue("id"))
	n.reply(w, r, list, err)
}

func (n *Node) handleExecOutput(w http.ResponseWriter, r *http.Request) {
	out, err := n.ExecOutput(r.PathValue("id"), r.PathValue("exec"))
	n.reply(w, r, out, err)
}

// ---- On disk ----

func (s *hibernateStore) historyPath(id string) string {
	return filepath.Join(filepath.Dir(s.dir), historyDirName, id+recordSuffix)
}

func (n *Node) readHistory(id string) ([]*execRun, error) {
	b, err := os.ReadFile(n.records.historyPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // deleted with the sandbox, a moment ago
	}
	if err != nil {
		return nil, err
	}
	key, err := n.records.key(false)
	if err != nil {
		return nil, err
	}
	plain, err := unsealWith(key, historyHeader, id, b)
	if err != nil {
		return nil, err
	}
	var outs []proto.ExecOutput
	if err := json.Unmarshal(plain, &outs); err != nil {
		return nil, errors.New("the exec history makes no sense")
	}
	runs := make([]*execRun, 0, len(outs))
	for _, o := range outs {
		runs = append(runs, newRun(o))
	}
	return runs, nil
}

func newRun(o proto.ExecOutput) *execRun {
	r := &execRun{rec: o.ExecRecord, stdout: tail{max: maxExecOutput}, stderr: tail{max: maxExecOutput}}
	r.stdout.Write([]byte(o.Stdout))
	r.stderr.Write([]byte(o.Stderr))
	return r
}

// saveHistory moves the history of a sandbox that sleeps, or whose node stops,
// to its file. When it can't, it stays in memory, and so it does while a command
// has not finished: the connections of a hibernated sandbox end a moment later,
// and the reaper comes back. Caller holds e.op.
func (n *Node) saveHistory(e *entry) {
	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	if n.records == nil || n.records.err != nil || h.saved || len(h.runs) == 0 {
		return
	}
	outs, open := outputs(h.runs)
	err := func() error {
		if !validRecordID(e.id) {
			return fmt.Errorf("sandbox id %q can't name a file", e.id)
		}
		key, err := n.records.key(true)
		if err != nil {
			return err
		}
		plain, err := json.Marshal(outs)
		if err != nil {
			return err
		}
		b, err := sealWith(key, historyHeader, e.id, plain)
		if err != nil {
			return err
		}
		path := n.records.historyPath(e.id)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return n.records.write(path, b)
	}()
	if err != nil {
		n.log.Warn("the exec history of a sandbox can't be saved", "sandbox", e.id, "err", err)
		return
	}
	if !open {
		h.runs, h.saved = nil, true
	}
}

// outputs are the runs for whoever has the sandbox next, for whom those that
// are still open were interrupted.
func outputs(runs []*execRun) (outs []proto.ExecOutput, open bool) {
	outs = make([]proto.ExecOutput, 0, len(runs))
	for _, r := range runs {
		o := r.output()
		if o.State == proto.ExecRunning {
			open = true
			o.State = proto.ExecInterrupted
		}
		outs = append(outs, o)
	}
	return outs, open
}

// dropHistory deletes the history of a sandbox that is being destroyed. Caller
// holds e.op.
func (n *Node) dropHistory(e *entry) {
	h := &e.history
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runs, h.saved = nil, false
	if n.records == nil || !validRecordID(e.id) {
		return
	}
	if err := os.Remove(n.records.historyPath(e.id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		n.log.Warn("the exec history of a destroyed sandbox is still on disk", "sandbox", e.id, "err", err)
	}
}

// findHistories gives the sandboxes that New took back their histories, and
// deletes those of the sandboxes that are gone. One whose record is still there
// but can't be read keeps its history as well.
func (n *Node) findHistories() {
	if n.records == nil || n.records.err != nil {
		return
	}
	dir := filepath.Dir(n.records.historyPath("x"))
	files, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			n.log.Warn("can't read the exec histories", "dir", dir, "err", err)
		}
		return
	}
	for _, f := range files {
		id, ok := strings.CutSuffix(f.Name(), recordSuffix)
		if ok {
			if e, here := n.get(id); here {
				e.history.saved = e.history.runs == nil // else it was read already, see takeRunning
				continue
			}
			if _, err := os.Stat(n.records.path(id, recordSuffix)); err == nil {
				continue
			}
		} else if !strings.HasPrefix(f.Name(), recordTmp) {
			continue
		}
		n.ownLater(func() {
			if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
				n.log.Warn("could not remove the exec history of a lost sandbox", "file", f.Name(), "err", err)
			}
		})
	}
}

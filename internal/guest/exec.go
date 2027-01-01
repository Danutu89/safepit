package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

const (
	// maxOutput bounds captured stdout/stderr of a non-streaming exec: more than
	// that loses its middle.
	maxOutput = 8 << 20
	// waitDelay is how long what a command left behind may keep its output open
	// after it exits (or was killed): a grandchild cannot hang an exec forever.
	// It doesn't limit how long the output takes to reach the client.
	waitDelay = 2 * time.Second
	// defaultTimeout applies to foreground commands without timeout_ms.
	defaultTimeout = 10 * time.Minute
)

type bgProc struct {
	cmdGroup
	cmd       []string
	startedAt time.Time
	endedAt   time.Time
	exitCode  int
	oom       oomWatch
	oomKilled bool
	oomKills  int // once it ended
	timedOut  bool
	stopped   bool // somebody asked for its end
	copying   bool // it began in the foreground, and its output still comes
	c         *exec.Cmd
}

func (p *bgProc) snapshot() proto.Process {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := proto.Process{PID: p.pid, Cmd: p.cmd, StartedAt: p.startedAt, Running: p.live(), ExitCode: p.exitCode, OOMKilled: p.oomKilled, OOMKills: p.oomKills, TimedOut: p.timedOut}
	if s.Running {
		s.OOMKills = p.oom.kills()
	}
	if !s.Running && !p.endedAt.IsZero() {
		at := p.endedAt.UTC()
		s.EndedAt = &at
	}
	return s
}

// live reports whether more may come from the process. Call with mu held.
func (p *bgProc) live() bool { return p.running || p.copying }

func (s *Server) runningBackground() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.procs {
		p.mu.Lock()
		if p.live() {
			n++
		}
		p.mu.Unlock()
	}
	return n
}

func (s *Server) buildCmd(ctx context.Context, req proto.ExecRequest) (*exec.Cmd, []string, error) {
	argv := req.Cmd
	if req.Shell != "" {
		argv = []string{"/bin/sh", "-c", req.Shell}
	}
	if len(argv) == 0 {
		return nil, nil, errors.New("cmd or shell is required")
	}
	cwd := s.cfg.Workdir
	var as *user.User
	if req.User != "" {
		var err error
		if as, err = s.lookupUser(req.User); err != nil {
			return nil, nil, err
		}
		if st, err := os.Stat(as.HomeDir); err == nil && st.IsDir() {
			cwd = as.HomeDir
		}
	}
	if req.Cwd != "" {
		p, err := s.resolve(req.Cwd)
		if err != nil {
			return nil, nil, err
		}
		cwd = p
	}
	env := slices.Clone(s.cfg.BaseEnv)
	if s.cfg.BaseEnv == nil {
		env = os.Environ()
	}
	for _, kv := range sortedEnv(s.snapshotEnv()) {
		env = append(env, kv)
	}
	if as != nil {
		env = append(env, "HOME="+as.HomeDir, "USER="+as.Username, "LOGNAME="+as.Username)
	}
	env = append(env, s.authEnv()...)
	for _, kv := range sortedEnv(req.Env) {
		env = append(env, kv)
	}
	c := command(ctx, argv, env)
	c.Dir, c.Env = cwd, env
	// Otherwise the start fails naming the command, not the directory.
	if st, err := os.Stat(cwd); err != nil {
		c.Err = &os.PathError{Op: "chdir", Path: s.apiPath(cwd), Err: errors.Unwrap(err)}
	} else if !st.IsDir() {
		c.Err = &os.PathError{Op: "chdir", Path: s.apiPath(cwd), Err: syscall.ENOTDIR}
	}
	if req.Stdin != "" {
		c.Stdin = strings.NewReader(req.Stdin)
	}
	configureProc(c, ctx != nil)
	if as != nil {
		if err := runAs(c, as); err != nil {
			return nil, nil, fmt.Errorf("user %q: %w", req.User, err)
		}
	}
	c.WaitDelay = waitDelay
	return c, argv, nil
}

// lookupUser finds a user of the sandbox by name.
func (s *Server) lookupUser(name string) (*user.User, error) {
	if !s.cfg.SwitchUser {
		return nil, errors.New("user is not supported here: without isolation, everything runs as the user of the server")
	}
	u, err := user.Lookup(name)
	if err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return nil, fmt.Errorf("there is no user %q in the sandbox", name)
		}
		return nil, fmt.Errorf("user %q: %w", name, err)
	}
	return u, nil
}

// command is exec.CommandContext, or exec.Command without ctx, that looks for a
// command given without a path in the PATH of its own environment, where the user
// may have put a virtualenv first, and not in the agent's. It looks each time: to
// know that an answer from before still holds takes a stat of every directory up
// to that one, which is all that looking takes.
func command(ctx context.Context, argv, env []string) *exec.Cmd {
	file, found := lookPath(argv[0], env)
	if !found {
		file = "/" // exec would look for the name again
	}
	var c *exec.Cmd
	if ctx != nil {
		c = exec.CommandContext(ctx, file)
	} else {
		c = exec.Command(file)
	}
	if c.Args = argv; !found {
		c.Path, c.Err = argv[0], &exec.Error{Name: argv[0], Err: exec.ErrNotFound}
	}
	return c
}

// lookPath returns the file of a command in the PATH of env. A name that exec
// itself treats right comes back as it is.
func lookPath(name string, env []string) (file string, found bool) {
	if strings.ContainsRune(name, '/') {
		return name, true
	}
	path, set := "", false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path, set = v, true // the last one wins, as in exec.Cmd
		}
	}
	if !set || path == os.Getenv("PATH") {
		return name, true
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue // as exec.Command: never relative to the working directory
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, true
		}
	}
	return "", false
}

func sortedEnv(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	var req proto.ExecRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Background {
		limit, _ := strconv.Atoi(r.Header.Get(proto.HeaderStopAfter))
		s.execBackground(w, req, millis(max(limit, 0)))
		return
	}
	timeout := defaultTimeout
	if req.TimeoutMs > 0 {
		timeout = millis(req.TimeoutMs)
	}
	stream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if req.WaitMs > 0 && !stream {
		s.execWait(w, r, req, timeout, millis(req.WaitMs))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if stream {
		s.execStream(ctx, w, req)
		return
	}
	c, _, err := s.buildCmd(ctx, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	stdout, stderr := headTail{max: maxOutput}, headTail{max: maxOutput}
	c.Stdout, c.Stderr = &stdout, &stderr
	start := time.Now()
	wait := &jsonWait{w: w}
	// net/http cancels ctx, which ends the command, when a write fails.
	stop := s.keepPinging(wait.ping)
	oom := s.watchOOM()
	runErr := s.run(ctx, c)
	res := proto.ExecResult{
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		Truncated:  stdout.truncated() || stderr.truncated(),
		DurationMs: time.Since(start).Milliseconds(),
	}
	res.ExitCode, res.TimedOut, res.Error = exitInfo(runErr)
	res.OOMKilled, res.OOMKills = oom.killed(ctx, runErr), oom.kills()
	stop() // after the result: a slow client can hold up the last ping, not the command
	wait.finish(res)
}

// millis is ms as a duration. A larger number would overflow into one in the past.
func millis(ms int) time.Duration {
	return time.Duration(min(int64(ms), math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
}

// jsonWait writes the answer of an exec that isn't streamed. A command that
// takes long starts it early, with blank lines, which JSON allows before a
// value: the status is 200 whatever the command does.
type jsonWait struct {
	w       http.ResponseWriter
	started bool
}

func (j *jsonWait) ping() error {
	if !j.started {
		j.started = true
		j.w.Header().Set("Content-Type", "application/json")
		j.w.WriteHeader(http.StatusOK)
	}
	if _, err := io.WriteString(j.w, "\n"); err != nil {
		return err
	}
	return http.NewResponseController(j.w).Flush()
}

// finish comes after the last ping.
func (j *jsonWait) finish(res proto.ExecResult) {
	if j.started {
		json.NewEncoder(j.w).Encode(res)
		return
	}
	writeJSON(j.w, http.StatusOK, res)
}

func exitInfo(err error) (code int, timedOut bool, msg string) {
	if err == nil {
		return 0, false, ""
	}
	if errors.Is(err, errTimedOut) {
		return -1, true, errTimedOut.Error()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if lost := (*lostOutputError)(nil); errors.As(err, &lost) {
			return ee.ExitCode(), false, lost.Error()
		}
		if ee.ExitCode() >= 0 {
			return ee.ExitCode(), false, ""
		}
		return -1, false, ee.String()
	}
	return -1, false, err.Error()
}

func (s *Server) execStream(ctx context.Context, w http.ResponseWriter, req proto.ExecRequest) {
	c, _, err := s.buildCmd(ctx, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if fl != nil {
		fl.Flush()
	}
	sse := &sseWriter{w: w, fl: fl}
	stdout, stderr := sse.stream("stdout"), sse.stream("stderr")
	c.Stdout, c.Stderr = stdout, stderr
	// net/http cancels ctx, which ends the command, when a write fails.
	stop := s.keepPinging(sse.ping)
	oom := s.watchOOM()
	runErr := s.run(ctx, c)
	// Before anything that waits for the client: the time that takes isn't the command's.
	code, _, msg := exitInfo(runErr)
	killed, kills := oom.killed(ctx, runErr), oom.kills()
	stop()
	stdout.flush()
	stderr.flush()
	if msg != "" {
		sse.send(proto.ExecEvent{Type: "error", Data: msg})
	}
	sse.send(proto.ExecEvent{Type: "exit", ExitCode: code, OOMKilled: killed, OOMKills: kills})
}

// execBackground starts a command that nobody waits for. After limit, unless that
// is 0, it is stopped with all that it started. Only the node asks for that: the
// timeout_ms of a client has never ended a background process.
func (s *Server) execBackground(w http.ResponseWriter, req proto.ExecRequest, limit time.Duration) {
	c, argv, err := s.buildCmd(nil, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	logf, err := os.CreateTemp(s.cfg.StateDir, "proc-*.log")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Appending, or a script that opens /dev/stdout itself would write over the
	// output before it.
	whole := logf // for the limits: reads, and writes anywhere
	logf, err = os.OpenFile(whole.Name(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		whole.Close()
		os.Remove(whole.Name())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := ownLog(c, logf); err != nil {
		logf.Close()
		whole.Close()
		os.Remove(logf.Name())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	c.Stdout, c.Stderr = logf, logf
	p := &bgProc{cmd: argv, startedAt: time.Now(), c: c, oom: s.watchOOM()}
	if err := s.start(c, &p.cmdGroup); err != nil {
		logf.Close()
		whole.Close()
		os.Remove(logf.Name())
		writeJSON(w, http.StatusOK, proto.ExecResult{ExitCode: -1, Error: err.Error()})
		return
	}
	final := filepath.Join(s.cfg.StateDir, fmt.Sprintf("proc-%d.log", p.pid))
	os.Rename(logf.Name(), final)
	s.mu.Lock()
	s.procs[p.pid] = p
	s.mu.Unlock()
	s.watchLog(&bgLog{p: p, f: whole, path: final})
	var late atomic.Bool
	deadline := time.NewTimer(limit)
	if limit == 0 {
		deadline.Stop()
	}
	ended := make(chan struct{})
	go func() {
		select {
		case <-ended:
		case <-deadline.C:
			late.Store(true)
			p.kill()
		}
	}()
	go func() {
		err := c.Wait()
		deadline.Stop()
		close(ended)
		logf.Close()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			code = -1
		}
		p.mu.Lock()
		p.running = false
		p.endedAt = time.Now()
		p.exitCode = code
		// It may have ended by itself in the moment that its time was up.
		p.timedOut = err != nil && late.Load()
		p.oomKilled, p.oomKills = !p.stopped && !p.timedOut && p.oom.killed(nil, err), p.oom.kills()
		p.groupGone()
		p.mu.Unlock()
		s.wakeLogs()
		s.leaderExited()
		s.touch()
	}()
	if limit > 0 {
		w.Header().Set(proto.HeaderStopAfter, strconv.FormatInt(limit.Milliseconds(), 10))
	}
	writeJSON(w, http.StatusOK, proto.ExecResult{PID: p.pid})
}

func (s *Server) handleListProcs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	out := make([]proto.Process, 0, len(s.procs))
	for _, p := range s.procs {
		out = append(out, p.snapshot())
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleKillProc(w http.ResponseWriter, r *http.Request) {
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad pid")
		return
	}
	s.mu.Lock()
	p := s.procs[pid]
	s.mu.Unlock()
	if p == nil {
		writeErr(w, http.StatusNotFound, "no such background process")
		return
	}
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.kill()
	writeJSON(w, http.StatusOK, p.snapshot())
}

// sseWriter serializes events from stdout and stderr onto one response.
type sseWriter struct {
	mu  sync.Mutex
	w   io.Writer
	fl  http.Flusher
	buf []byte // of the last event, for the next one
}

func (s *sseWriter) send(ev proto.ExecEvent) {
	b, _ := json.Marshal(ev)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.event(ev.Type, func(buf []byte) []byte { return append(buf, b...) })
}

// output is send of an ExecEvent{Type: kind} whose Data is text, without a copy of
// it for each step: all the output of a command comes by here. A character has to
// be whole within one of the parts.
func (s *sseWriter) output(kind string, text ...[]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.event(kind, func(buf []byte) []byte {
		buf = append(append(append(buf, `{"type":"`...), kind...), `","data":"`...)
		for _, t := range text {
			buf = appendJSONText(buf, t)
		}
		return append(buf, `"}`...)
	})
}

// event writes one event, whose data write appends. Caller holds s.mu.
func (s *sseWriter) event(kind string, write func([]byte) []byte) {
	buf := append(append(append(s.buf[:0], "event: "...), kind...), "\ndata: "...)
	buf = append(write(buf), "\n\n"...)
	s.w.Write(buf)
	if s.fl != nil {
		s.fl.Flush()
	}
	if s.buf = buf; cap(buf) > maxKeptEvent {
		s.buf = nil
	}
}

// maxKeptEvent is what one stream keeps between two events: what 32 KiB of text,
// the most that os/exec copies at once, usually take.
const maxKeptEvent = 128 << 10

const hexDigits = "0123456789abcdef"

// appendJSONText appends b as encoding/json writes it inside a string: also <, >,
// & and U+2028, which are safe that way wherever the text ends up.
func appendJSONText(dst, b []byte) []byte {
	start := 0
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			if jsonPlain[c] {
				i++
				continue
			}
			dst = append(dst, b[start:i]...)
			switch c {
			case '\\', '"':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(append(dst, b[start:i]...), "\ufffd"...)
		case r == '\u2028' || r == '\u2029':
			dst = append(append(dst, b[start:i]...), '\\', 'u', '2', '0', '2', hexDigits[r&0xf])
		default:
			i += size
			continue
		}
		i += size
		start = i
	}
	return append(dst, b[start:]...)
}

// jsonPlain are the ASCII characters that stay as they are.
var jsonPlain = func() (plain [utf8.RuneSelf]bool) {
	for c := ' '; c < utf8.RuneSelf; c++ {
		plain[c] = !strings.ContainsRune(`"\<>&`, c)
	}
	return plain
}()

// ping sends a comment, which readers of SSE skip.
func (s *sseWriter) ping() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := io.WriteString(s.w, ": ping\n\n")
	if s.fl != nil {
		s.fl.Flush()
	}
	return err
}

func (s *sseWriter) stream(kind string) *sseStream {
	return &sseStream{sse: s, kind: kind}
}

// sseStream turns one output stream into events. Events carry JSON strings,
// so a character split between two reads is held back until it is complete:
// encoded in halves, both would turn into U+FFFD.
type sseStream struct {
	sse  *sseWriter
	kind string

	mu    sync.Mutex
	held  []byte                // incomplete UTF-8 sequence, at most utf8.UTFMax-1 bytes
	space [2 * utf8.UTFMax]byte // for held
}

func (s *sseStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0 // bytes of p that belong to the character in held
	for len(s.held) > 0 && n < min(len(p), utf8.UTFMax-1) && !utf8.RuneStart(p[n]) {
		n++
	}
	s.held = append(s.held, p[:n]...)
	if n == len(p) && incompleteTail(s.held) > 0 {
		return n, nil
	}
	rest := p[n:]
	cut := len(rest) - incompleteTail(rest)
	if len(s.held)+cut > 0 {
		s.sse.output(s.kind, s.held, rest[:cut])
	}
	s.held = append(s.space[:0], rest[cut:]...)
	return len(p), nil
}

// flush sends what was held back; the stream ended inside a character.
func (s *sseStream) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) > 0 {
		s.sse.output(s.kind, s.held)
		s.held = nil
	}
}

// incompleteTail returns how many bytes at the end of b start a UTF-8
// sequence that more input could still complete.
func incompleteTail(b []byte) int {
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if c := b[len(b)-i]; utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return i
			}
			return 0
		}
	}
	return 0
}

// limitedBuffer keeps the first max bytes. The buffer isn't embedded: io.Copy
// would use its ReadFrom, which knows no limit.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.max - b.buf.Len()
	if room <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		b.buf.Write(p[:room])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

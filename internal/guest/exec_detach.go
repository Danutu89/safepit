package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// execWait runs a foreground command for a client that waits at most wait for
// its end (ExecRequest.WaitMs). If it still runs then, it goes on as a
// background process, whose log has all the output from the start.
func (s *Server) execWait(w http.ResponseWriter, r *http.Request, req proto.ExecRequest, timeout, wait time.Duration) {
	// The command stops with the request, until it is let go.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	letGo := context.AfterFunc(r.Context(), func() { cancel(context.Canceled) })
	deadline := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	end := func() { letGo(); deadline.Stop(); cancel(nil) }

	c, argv, err := s.buildCmd(ctx, req)
	if err != nil {
		end()
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p := &bgProc{cmd: argv, startedAt: time.Now(), c: c, copying: true, oom: s.watchOOM()}
	out := s.newWaitOutput(p)
	c.Stdout, c.Stderr = out.stream(&out.stdout), out.stream(&out.stderr)

	answer := &jsonWait{w: w}
	stop := s.keepPinging(answer.ping)
	started, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- s.runIn(ctx, c, &p.cmdGroup, func() { close(started) }) }()

	finish := func(runErr error) {
		res := out.result()
		res.DurationMs = time.Since(p.startedAt).Milliseconds()
		res.ExitCode, res.TimedOut, res.Error = exitInfo(runErr)
		res.OOMKilled, res.OOMKills = p.oom.killed(ctx, runErr), p.oom.kills()
		keepEnds(r, &res)
		end()
		out.removeLog()
		stop()
		answer.finish(res)
	}
	over := time.NewTimer(wait)
	defer over.Stop()
	select {
	case runErr := <-done:
		finish(runErr)
		return
	case <-over.C:
	}
	select {
	case runErr := <-done:
		finish(runErr)
		return
	case <-started:
	}
	// Without a log its output would be lost; and a client that has gone ends it.
	if out.log == nil || !letGo() {
		finish(<-done)
		return
	}
	if req.TimeoutMs <= 0 {
		deadline.Stop() // the default is for who waits; no background process has one
	}
	res := out.detach()
	res.Running, res.PID, res.DurationMs = true, p.pid, time.Since(p.startedAt).Milliseconds()
	res.OOMKills = p.oom.kills()
	s.mu.Lock()
	s.procs[p.pid] = p
	s.mu.Unlock()
	s.watchLog(out.log)
	go func() {
		runErr := <-done
		code, timedOut, _ := exitInfo(runErr)
		if errors.Is(runErr, exec.ErrWaitDelay) {
			code = 0 // its own; only what it left behind held the output
		}
		killed, kills := p.oom.killed(ctx, runErr), p.oom.kills()
		end()
		p.mu.Lock()
		p.copying = false
		p.endedAt = time.Now()
		p.exitCode, p.timedOut = code, timedOut
		p.oomKilled, p.oomKills = !p.stopped && killed, kills
		p.groupGone()
		p.mu.Unlock()
		s.wakeLogs()
		s.touch()
	}()
	stop()
	answer.finish(res)
}

// waitOutput is the output of a command that execWait runs: its two ends for
// the answer, and all of it for the log that it needs if it goes on.
type waitOutput struct {
	s              *Server
	mu             sync.Mutex
	stdout, stderr headTail
	detached       bool
	log            *bgLog // nil if there can't be one, as on a full disk
	size           int64  // of the file
}

func (s *Server) newWaitOutput(p *bgProc) *waitOutput {
	o := &waitOutput{s: s, stdout: headTail{max: maxOutput}, stderr: headTail{max: maxOutput}}
	f, err := os.CreateTemp(s.cfg.StateDir, "proc-*.log")
	if err != nil {
		s.log.Warn("exec: no log for a command that may go on in the background", "err", err)
		return o
	}
	o.log = &bgLog{p: p, f: f, path: f.Name(), bounded: true}
	return o
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// stream is a writer for one of the two ends. It never fails: the command would
// be stopped for it.
func (o *waitOutput) stream(to *headTail) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if !o.detached {
			to.Write(p)
		}
		if o.log != nil {
			o.writeLog(p)
		}
		return len(p), nil
	})
}

// writeLog adds to the log and keeps it in its limits, which checkLogs leaves
// to it: two that move what is in a file would lose some of it.
func (o *waitOutput) writeLog(p []byte) {
	if limits := o.s.logLimits; o.size > 0 && o.size+int64(len(p)) > limits.size {
		o.s.checkingLogs.Lock()
		n, dropped, err := dropHead(o.log.f, o.size, limits.keep)
		if err == nil {
			o.size = n
			o.log.dropped += dropped
		}
		o.s.checkingLogs.Unlock()
		if err != nil {
			o.s.log.Warn("background process: shorten its log", "log", o.log.path, "err", err)
			return
		}
	}
	n, _ := o.log.f.WriteAt(p, o.size) // on a full disk the rest is lost, as for any log
	o.size += int64(n)
}

func (o *waitOutput) result() proto.ExecResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	return proto.ExecResult{
		Stdout:    o.stdout.String(),
		Stderr:    o.stderr.String(),
		Truncated: o.stdout.truncated() || o.stderr.truncated(),
	}
}

// detach returns the output so far. From here on it goes only to the log, which
// takes the name that the log of a background process has.
func (o *waitOutput) detach() proto.ExecResult {
	res := o.result()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.detached = true
	o.stdout, o.stderr = headTail{}, headTail{}
	path := filepath.Join(o.s.cfg.StateDir, fmt.Sprintf("proc-%d.log", o.log.p.pid))
	if err := os.Rename(o.log.path, path); err == nil {
		o.log.path = path
	}
	return res
}

func (o *waitOutput) removeLog() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.log != nil {
		o.log.f.Close()
		os.Remove(o.log.path)
		o.log = nil
	}
}

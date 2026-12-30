package guest

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"slices"
	"time"
)

// The output of a background process goes straight into a file, which the
// process may outlive the agent's interest in. logLimits bounds it.
type logLimits struct {
	// size is what one log may take. Above it, the older output goes and the
	// last keep bytes stay.
	size, keep int64
	// finished is how many logs of processes that ended are kept, the last
	// ones; one that ended less than grace ago stays whatever the number.
	finished int
	grace    time.Duration
}

var defaultLogLimits = logLimits{size: 8 << 20, keep: 4 << 20, finished: 16, grace: time.Minute}

// The pauses between two looks at the logs: short while one grows fast, long
// when no background process runs, or when the system tells about the next write.
const (
	logCheckFast = 50 * time.Millisecond
	logCheckSlow = 250 * time.Millisecond
	logCheckIdle = 10 * time.Second
	// logQuiet is how long nothing is written before the system is asked to tell:
	// a process that writes every moment would only make it tell every moment.
	logQuiet = time.Second
)

// logWatch tells, once for each arm, that a log was written to or cut.
type logWatch interface {
	arm(*os.File) bool // false: it can't
	close()
}

// droppedMark starts a log whose older output is gone.
const droppedMark = "[safepit: older output of this process was dropped]\n"

// bgLog is the log of one background process.
type bgLog struct {
	p *bgProc
	// f is the file itself: the sandbox may put anything else at path.
	f    *os.File
	path string
	seen int64 // its size at the last look
	// dropped is how many bytes the file has lost at its start, less those of
	// the mark there: what is at p in it was written at p+dropped. Guarded by
	// Server.checkingLogs.
	dropped int64
	// bounded: who writes to it keeps it in its limits (exec_detach.go).
	bounded bool
}

// watchLog adds the log of a process that was just started.
func (s *Server) watchLog(l *bgLog) {
	s.mu.Lock()
	s.logs = append(s.logs, l)
	start := !s.watchingLogs
	s.watchingLogs = true
	s.mu.Unlock()
	if start {
		go s.watchLogs()
		return
	}
	select {
	case s.logStarted <- struct{}{}:
	default: // it was told already
	}
}

// wakeLogs ends a wait for the next write.
func (s *Server) wakeLogs() {
	select {
	case s.logWoken <- struct{}{}:
	default: // it was told already
	}
}

func (s *Server) watchLogs() {
	pause := logCheckFast
	t := time.NewTimer(pause)
	defer t.Stop()
	var watch logWatch
	defer func() {
		if watch != nil {
			watch.close()
		}
	}()
	waits := false                      // for a write that watch tells about
	quietAt := time.Now().Add(logQuiet) // when it may, if nothing is written until then
	var looked time.Time
	for {
		select {
		case <-s.stopLogs:
			return
		case <-s.logStarted:
			pause, waits, quietAt = logCheckFast, false, time.Now().Add(logQuiet)
		case <-s.logWoken:
			if !waits {
				continue // the timer comes soon enough
			}
			pause, waits, quietAt = logCheckSlow, false, time.Now().Add(logQuiet)
			// Not sooner after the last look than if there were no watch.
			t.Reset(max(logCheckFast, logCheckSlow-time.Since(looked)))
			continue
		case <-t.C:
			grew, written, running := s.checkLogs()
			looked, waits = time.Now(), false
			if written {
				quietAt = looked.Add(logQuiet)
			}
			if running && !grew && !looked.Before(quietAt) {
				if watch == nil {
					watch = s.newLogWatch(s.wakeLogs)
				}
				if waits = watch != nil && s.armLogs(watch); !waits {
					quietAt = looked.Add(logCheckIdle) // not at every look
				}
			}
			switch {
			case grew:
				pause = logCheckFast
			case waits:
				// Also in case the watch is lost, as it may be in a restored sandbox.
				pause = logCheckIdle
			case running:
				pause = min(2*pause, logCheckSlow)
			default:
				pause = min(2*pause, logCheckIdle)
			}
		}
		t.Reset(pause)
	}
}

// armLogs has watch tell about the next write to any log, and reports whether
// it will and nothing was written since the last look.
func (s *Server) armLogs(watch logWatch) bool {
	s.checkingLogs.Lock()
	defer s.checkingLogs.Unlock()
	s.mu.Lock()
	logs := slices.Clone(s.logs)
	s.mu.Unlock()
	for _, l := range logs {
		if l.bounded {
			continue
		}
		if !watch.arm(l.f) {
			return false
		}
		if fi, err := l.f.Stat(); err != nil || fi.Size() != l.seen {
			return false // written before the watch was there: it won't tell
		}
	}
	return true
}

// checkLogs applies the limits. grew says whether a log got much longer since
// the last time, written whether one that it bounds changed at all, running
// whether a background process still runs.
func (s *Server) checkLogs() (grew, written, running bool) {
	s.checkingLogs.Lock()
	defer s.checkingLogs.Unlock()
	s.logChecks++
	s.mu.Lock()
	logs := slices.Clone(s.logs)
	s.mu.Unlock()
	type ended struct {
		l  *bgLog
		at time.Time
	}
	var finished []ended
	for _, l := range logs {
		if fi, err := l.f.Stat(); err == nil {
			size := fi.Size()
			grew = grew || size-l.seen > s.logLimits.size/16
			written = written || !l.bounded && size != l.seen
			if !l.bounded && fileUsage(fi) > s.logLimits.size {
				grew = true
				if n, dropped, err := dropHead(l.f, size, s.logLimits.keep); err != nil {
					s.log.Warn("background process: shorten its log", "log", l.path, "err", err)
				} else {
					size = n
					l.dropped += dropped
				}
			}
			l.seen = size
		}
		l.p.mu.Lock()
		if l.p.live() {
			running = true
		} else {
			finished = append(finished, ended{l, l.p.endedAt})
		}
		l.p.mu.Unlock()
	}
	slices.SortFunc(finished, func(a, b ended) int { return a.at.Compare(b.at) })
	if extra := len(finished) - s.logLimits.finished; extra > 0 {
		var over []*bgLog
		for _, e := range finished {
			if time.Since(e.at) >= s.logLimits.grace {
				over = append(over, e.l)
			}
		}
		for _, l := range s.unwritten(over) {
			if extra--; extra < 0 {
				break
			}
			s.removeLog(l)
		}
	}
	return grew, written, running
}

// unwritten returns those of logs that nothing can write to any more. While
// something can, a deleted file would go on taking space, where nobody sees or
// bounds it.
func (s *Server) unwritten(logs []*bgLog) []*bgLog {
	logs = slices.DeleteFunc(logs, func(l *bgLog) bool {
		l.p.mu.Lock()
		defer l.p.mu.Unlock()
		return !l.p.groupGone()
	})
	if len(logs) == 0 {
		return nil
	}
	files := make([]*os.File, len(logs))
	for i, l := range logs {
		files[i] = l.f
	}
	open := s.openElsewhere(files)
	return slices.DeleteFunc(logs, func(l *bgLog) bool { return open[l.f] })
}

func (s *Server) removeLog(l *bgLog) {
	// Its name may belong to a newer process with the same PID by now.
	if own, err := l.f.Stat(); err == nil {
		if at, err := os.Lstat(l.path); err == nil && os.SameFile(own, at) {
			_ = os.Remove(l.path)
		}
	}
	l.f.Close()
	s.mu.Lock()
	s.logs = slices.DeleteFunc(s.logs, func(o *bgLog) bool { return o == l })
	s.mu.Unlock()
}

// dropHead leaves the last keep bytes of the file, from the start of a line,
// after droppedMark, and returns its new size and by how much what stays has moved
// towards the start. Whoever writes to it appends, and
// goes on after them: only what is written in the instant between the last read
// and the cut is lost.
func dropHead(f *os.File, size, keep int64) (left, moved int64, err error) {
	buf := make([]byte, 256<<10)
	from := max(size-keep, int64(len(droppedMark)))
	n, err := f.ReadAt(buf, from)
	if err != nil && err != io.EOF {
		return 0, 0, err
	}
	if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
		from += int64(i) + 1
	}
	if _, err := f.WriteAt([]byte(droppedMark), 0); err != nil {
		return 0, 0, err
	}
	// The copy goes towards the start, so it never overtakes what it reads.
	to := int64(len(droppedMark))
	for copied := int64(0); copied < 2*keep; { // more only if the writer is faster
		n, rerr := f.ReadAt(buf, from+copied)
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], to+copied); err != nil {
				return 0, 0, fmt.Errorf("move the end of the log: %w", err)
			}
			copied += int64(n)
			size = to + copied
			continue
		}
		if rerr != nil && rerr != io.EOF {
			return 0, 0, rerr
		}
		break
	}
	return size, from - to, f.Truncate(size)
}

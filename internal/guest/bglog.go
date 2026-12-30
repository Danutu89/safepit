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
// when no background process runs.
const (
	logCheckFast = 50 * time.Millisecond
	logCheckSlow = 250 * time.Millisecond
	logCheckHeld = time.Second // only what ended processes left running can write
	logCheckIdle = 10 * time.Second
)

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
	// For the node's copy (sandboxlog.go): id and source are set by watchLog, and
	// what is before base was printed in the sandbox that this one is a copy of.
	id     uint64
	source string
	base   int64
	// held: its process has ended, and at heldAt something else had it open, such
	// as the service that a start hook left running.
	held   bool
	heldAt time.Time
}

// watchLog adds the log of a process that was just started.
func (s *Server) watchLog(l *bgLog) {
	s.mu.Lock()
	s.logSeq++
	l.id = s.logSeq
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

func (s *Server) watchLogs() {
	pause := logCheckFast
	t := time.NewTimer(pause)
	defer t.Stop()
	for {
		select {
		case <-s.stopLogs:
			return
		case <-s.logStarted:
			pause = logCheckFast
		case <-t.C:
			grew, running, held := s.checkLogs()
			switch {
			case grew:
				pause = logCheckFast
			case running:
				pause = min(2*pause, logCheckSlow)
			case held:
				pause = min(2*pause, logCheckHeld)
			default:
				pause = min(2*pause, logCheckIdle)
			}
		}
		t.Reset(pause)
	}
}

// checkLogs applies the limits. grew says whether a log got much longer since
// the last time, running whether a background process still runs, and held whether
// something that one left behind may still write.
func (s *Server) checkLogs() (grew, running, held bool) {
	s.checkingLogs.Lock()
	defer s.checkingLogs.Unlock()
	s.mu.Lock()
	logs := slices.Clone(s.logs)
	s.mu.Unlock()
	type ended struct {
		l  *bgLog
		at time.Time
	}
	var finished []ended
	changed := false
	for _, l := range logs {
		if fi, err := l.f.Stat(); err == nil {
			size := fi.Size()
			grew = grew || size-l.seen > s.logLimits.size/16
			if !l.bounded && fileUsage(fi) > s.logLimits.size {
				grew = true
				if n, dropped, err := dropHead(l.f, size, s.logLimits.keep); err != nil {
					s.log.Warn("background process: shorten its log", "log", l.path, "err", err)
				} else {
					size = n
					l.dropped += dropped
				}
			}
			changed = changed || size != l.seen
			l.seen = size
		}
		l.p.mu.Lock()
		live, endedAt := l.p.live(), l.p.endedAt
		l.p.mu.Unlock()
		if live {
			running = true
			continue
		}
		finished = append(finished, ended{l, endedAt})
		// A file that nobody has open stays so: only who has it passes it on.
		if first := l.heldAt.IsZero(); first || l.held && time.Since(l.heldAt) >= logCheckIdle {
			l.held, l.heldAt = openElsewhere(l.f), time.Now()
		}
		held = held || l.held
	}
	if changed {
		s.tellLogs()
	}
	slices.SortFunc(finished, func(a, b ended) int { return a.at.Compare(b.at) })
	extra := len(finished) - s.logLimits.finished
	for _, e := range finished {
		if extra <= 0 {
			break
		}
		if time.Since(e.at) >= s.logLimits.grace && s.removeLog(e.l) {
			extra--
		}
	}
	return grew, running, held
}

// removeLog deletes a log that nothing can write to any more. While something
// can, the file would go on taking space, where nobody sees or bounds it.
func (s *Server) removeLog(l *bgLog) bool {
	l.p.mu.Lock()
	gone := l.p.groupGone()
	l.p.mu.Unlock()
	if !gone || openElsewhere(l.f) {
		return false
	}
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
	return true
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

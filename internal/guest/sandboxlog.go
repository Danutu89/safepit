package guest

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The node copies what start hooks and background processes print out of the
// sandbox. It asks with a long request, which is answered once checkLogs has
// seen a log grow: while nothing is printed, it costs nothing.

const (
	// maxLogsAnswer is how much output one answer has.
	maxLogsAnswer = 256 << 10
	// minLogPart is what each process gets of it at least, however many print.
	minLogPart = 4 << 10
	maxLogWait = 5 * time.Minute
)

// logCursor says how far the node has read. Run tells the processes of this
// agent from those of another one, whose numbers in At mean something else.
type logCursor struct {
	Run string           `json:"run"`
	At  map[string]int64 `json:"at,omitempty"`
}

// newLogFile makes the log of c, which has not started. whole is for the limits:
// it reads, and writes anywhere. c gets the other one: appending, or a script that
// opens /dev/stdout itself would write over the output before it.
func (s *Server) newLogFile(c *exec.Cmd) (whole, out *os.File, err error) {
	whole, err = os.CreateTemp(s.cfg.StateDir, "proc-*.log")
	if err != nil {
		return nil, nil, err
	}
	out, err = os.OpenFile(whole.Name(), os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		if err = ownLog(c, out); err == nil {
			return whole, out, nil
		}
		out.Close()
	}
	whole.Close()
	os.Remove(whole.Name())
	return nil, nil, err
}

// tellLogs answers the requests that wait for output.
func (s *Server) tellLogs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.logsGrew)
	s.logsGrew = make(chan struct{})
}

// ownLogs begins the logs of a sandbox that is a copy of another one: what was
// printed until now is the other one's.
func (s *Server) ownLogs() {
	s.checkingLogs.Lock()
	defer s.checkingLogs.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logRun = rand.Text()
	for _, l := range s.logs {
		if fi, err := l.f.Stat(); err == nil {
			l.base = fi.Size() + l.dropped
		}
	}
}

// handleReadLogs is POST /v1/logs/read. It isn't activity: the node asks by itself.
func (s *Server) handleReadLogs(w http.ResponseWriter, r *http.Request) {
	var req proto.GuestLogsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var after logCursor
	if req.After != "" && json.Unmarshal([]byte(req.After), &after) != nil {
		writeErr(w, http.StatusBadRequest, "bad after")
		return
	}
	wait := time.NewTimer(min(millis(max(req.WaitMs, 0)), maxLogWait))
	defer wait.Stop()
	for over := req.WaitMs <= 0; ; {
		s.mu.Lock()
		grew := s.logsGrew // before the look: what comes after it isn't missed
		s.mu.Unlock()
		res := s.readLogs(after, req.Skip, max(req.Behind, 0))
		if over || req.Skip || len(res.Parts) > 0 {
			writeJSON(w, http.StatusOK, res)
			return
		}
		select {
		case <-grew:
		case <-wait.C:
			over = true
		case <-s.stopLogs:
			over = true
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) readLogs(after logCursor, skip bool, behind int64) proto.GuestLogs {
	// Nothing moves in the files, and they stay open, while this is held.
	s.checkingLogs.Lock()
	defer s.checkingLogs.Unlock()
	s.mu.Lock()
	logs := slices.Clone(s.logs)
	next := logCursor{Run: s.logRun, At: make(map[string]int64, len(logs))}
	s.mu.Unlock()
	if after.Run != next.Run {
		after.At = nil
	}
	type news struct {
		l         *bgLog
		from, end int64 // as l.dropped counts
		lost      int64
	}
	var all []news
	for _, l := range logs {
		fi, err := l.f.Stat()
		if err != nil {
			continue
		}
		end := fi.Size() + l.dropped
		// A program may have emptied its log, and then it is shorter than it was.
		at := min(max(after.At[l.key()], l.base), end)
		if skip {
			at = end
		}
		from := at
		if l.dropped > 0 {
			from = max(from, l.dropped+int64(len(droppedMark)))
		}
		if behind > 0 {
			from = max(from, end-behind)
		}
		from = min(from, end)
		next.At[l.key()] = at
		if from < end {
			all = append(all, news{l, from, end, from - at})
		}
	}
	res := proto.GuestLogs{Parts: []proto.GuestLogPart{}}
	if len(all) > 0 {
		share, room := max(maxLogsAnswer/len(all), minLogPart), maxLogsAnswer
		// Not always the same first: with very many, the last ones get nothing.
		first := int(time.Now().UnixNano() % int64(len(all)))
		for _, x := range append(all[first:], all[:first]...) {
			if room < minLogPart || len(res.Parts) == proto.MaxGuestLogParts {
				res.More = true
				break
			}
			data, more := x.l.part(x.from, x.end, min(share, room))
			res.More = res.More || more
			if len(data) == 0 {
				continue
			}
			room -= len(data)
			next.At[x.l.key()] = x.from + int64(len(data))
			res.Parts = append(res.Parts, proto.GuestLogPart{Source: x.l.source, PID: x.l.p.pid, Data: data, Lost: x.lost})
		}
	}
	b, _ := json.Marshal(next)
	res.Cursor = string(b)
	return res
}

func (l *bgLog) key() string { return strconv.FormatUint(l.id, 10) }

// part reads at most limit bytes of the log, up to the end of a line where it
// has to stop before the end. Call with Server.checkingLogs held.
func (l *bgLog) part(from, end int64, limit int) (data []byte, more bool) {
	data = make([]byte, min(end-from, int64(limit)))
	n, err := l.f.ReadAt(data, from-l.dropped)
	if err != nil && err != io.EOF {
		return nil, false
	}
	data = data[:n]
	if more = from+int64(n) < end; more {
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			return data[:i+1], true
		}
	}
	l.p.mu.Lock()
	live := l.p.live() || !l.p.groupGone()
	l.p.mu.Unlock()
	if more || live { // the rest of a character is still to come
		data = data[:n-incompleteTail(data)]
	}
	return data, more
}

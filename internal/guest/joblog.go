package guest

import (
	"io"
	"net/http"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
)

// maxLogChunk is how much of a log one answer has.
const maxLogChunk = 1 << 20

// handleProcLog answers with a part of the output of a background process, from
// ?offset= on. Offsets count all that it ever wrote, so that who reads on from
// where the last answer ended misses nothing when the start of the log is
// dropped meanwhile.
func (s *Server) handleProcLog(w http.ResponseWriter, r *http.Request) {
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad pid")
		return
	}
	var offset int64
	if v := r.URL.Query().Get("offset"); v != "" {
		if offset, err = strconv.ParseInt(v, 10, 64); err != nil || offset < 0 {
			writeErr(w, http.StatusBadRequest, "offset must be a number that is not negative")
			return
		}
	}
	most := int64(maxLogChunk)
	if n, err := strconv.ParseInt(r.Header.Get(proto.HeaderLogLimit), 10, 64); err == nil && n >= 0 {
		most = min(n, most)
	}
	part, from, end, err := s.readLog(pid, offset, most)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if end < 0 {
		writeErr(w, http.StatusNotFound, "no log of such a background process: it was never here, or it ended and its log was removed")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set(proto.HeaderLogOffset, strconv.FormatInt(from, 10))
	w.Header().Set(proto.HeaderLogEnd, strconv.FormatInt(end, 10))
	w.Write(part)
}

// readLog reads at most most bytes from the log of a process. end is -1 when there is none.
func (s *Server) readLog(pid int, offset, most int64) (part []byte, from, end int64, err error) {
	// Nothing moves in the file, and it stays open, while this is held.
	s.checkingLogs.Lock()
	defer s.checkingLogs.Unlock()
	s.mu.Lock()
	var l *bgLog
	for _, o := range s.logs {
		if o.p.pid == pid { // the last one: a PID can come back
			l = o
		}
	}
	s.mu.Unlock()
	if l == nil {
		return nil, 0, -1, nil
	}
	st, err := l.f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	at := offset - l.dropped
	if l.dropped > 0 && at < int64(len(droppedMark)) {
		at = 0 // with the mark, where something is missing
	}
	at = min(at, st.Size())
	part = make([]byte, min(st.Size()-at, most))
	n, err := l.f.ReadAt(part, at)
	if err != nil && err != io.EOF {
		return nil, 0, 0, err
	}
	return part[:n], at + l.dropped, st.Size() + l.dropped, nil
}

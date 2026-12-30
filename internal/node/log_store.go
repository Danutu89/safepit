package node

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The logs of the sandboxes, as the node copied them out (logs.go), each in a
// directory of its own that exists once something was printed:
//
//	<StateDir>/logs/<id>/<number of its first entry>.log
//	<StateDir>/logs/<id>/state
//
// A file is a row of entries, each encrypted with the key of the hibernation
// records: programs print what they shouldn't. Entries are numbered from 1 without
// a gap, and the number is the cursor. When all files together would pass the
// limit, the oldest one goes. Nothing is synced: a machine that loses power may lose
// the last entries, and what is cut short at the end of a file is dropped.
//
// Nothing here comes from the guest but the text and the name of its source; no
// path does.

const (
	logsDirName   = "logs"
	logFileSuffix = ".log"
	logStateName  = "state"
	logHeader     = "Safepit sandbox log v1\n"

	// logFiles is into how many files the logs of a sandbox are divided: that
	// part of them goes at once.
	logFiles = 4
	// maxLogText bounds the text of one entry; a longer one becomes several.
	maxLogText = 16 << 10
	// logFrame is before each entry: its length, and its number.
	logFrame = 4 + 8
	// maxLogFrame is more than an entry takes, with every byte escaped.
	maxLogFrame = 8*maxLogText + 4<<10
	// maxLogPage bounds the entries of one answer, as they are on the disk.
	maxLogPage = 1 << 20
	// maxGoneLogs bounds what the sandboxes that are gone leave behind, all
	// together: whoever creates sandboxes can also end them.
	maxGoneLogs = 1 << 30
	// MinLogSize is the least that Config.LogSize may be, but for 0.
	MinLogSize = 1 << 20
)

type logStore struct {
	dir  string
	size int64         // of the logs of one sandbox
	keep time.Duration // after the sandbox is gone
	off  bool          // nothing is added or read: it only forgets
	log  *slog.Logger

	readKey func(create bool) ([]byte, error)
	cipher  atomic.Pointer[[]byte] // the key, once it was read

	mu     sync.Mutex
	logs   map[string]*sandboxLog // those with a directory, and of running sandboxes
	pruned time.Time              // when that was done last
}

// sandboxLog is the log of one sandbox. All of its files are used under mu.
type sandboxLog struct {
	s  *logStore
	id string

	mu    sync.Mutex
	ready bool // files, next and state are known
	files []logFile
	next  uint64 // the number of the next entry
	f     *os.File
	state logState
}

type logFile struct {
	first uint64
	size  int64
}

// logState is the file beside the entries.
type logState struct {
	// Cursor is where the guest is to go on, in its own words.
	Cursor string `json:"cursor,omitempty"`
	// Skip: the guest has output from before that isn't wanted.
	Skip bool `json:"skip,omitempty"`
	// Next is the number of the next entry, for when no file tells: the owner had
	// the log deleted.
	Next uint64 `json:"next,omitempty"`
	// Gone is when the sandbox was.
	Gone time.Time `json:"gone,omitzero"`
}

func newLogStore(stateDir string, size int64, keep time.Duration, key func(create bool) ([]byte, error), log *slog.Logger) *logStore {
	return &logStore{dir: filepath.Join(stateDir, logsDirName), size: size, keep: keep, log: log, logs: map[string]*sandboxLog{}, readKey: key}
}

func (s *logStore) key() ([]byte, error) {
	if k := s.cipher.Load(); k != nil {
		return *k, nil
	}
	k, err := s.readKey(true)
	if err == nil {
		s.cipher.Store(&k)
	}
	return k, err
}

// find lists what the node before this one left. The logs of a sandbox that here
// doesn't know are of one that is gone.
func (s *logStore) find(here func(id string) bool) {
	dirs, err := os.ReadDir(s.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Warn("can't read the logs of the sandboxes", "dir", s.dir, "err", err)
		}
		return
	}
	for _, d := range dirs {
		if id := d.Name(); validRecordID(id) && d.IsDir() && !here(id) {
			s.gone(id, time.Now())
		}
	}
}

// findGone is find when nobody can say which sandboxes there are: it lists only the
// logs that are marked.
func (s *logStore) findGone() {
	dirs, _ := os.ReadDir(s.dir)
	for _, d := range dirs {
		l := s.of(d.Name(), false)
		if l == nil {
			continue
		}
		l.mu.Lock()
		if err := l.open(); err != nil {
			s.log.Warn("the log of a sandbox can't be read", "sandbox", l.id, "err", err)
		}
		l.mu.Unlock()
	}
}

// forget deletes all logs.
func (s *logStore) forget() {
	dirs, _ := os.ReadDir(s.dir)
	for _, d := range dirs {
		if !validRecordID(d.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.dir, d.Name())); err != nil {
			s.log.Warn("the log of a sandbox can't be deleted", "sandbox", d.Name(), "err", err)
		}
	}
}

// clear deletes what is kept of a sandbox. One that is still there goes on with
// what it prints from now on, and with the next number.
func (s *logStore) clear(id string) error {
	l := s.of(id, false)
	if l == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.open(); err != nil {
		return err
	}
	l.close()
	if !l.state.Gone.IsZero() {
		if err := os.RemoveAll(l.path("")); err != nil {
			return err
		}
		l.files = nil
		delete(s.logs, id)
		return nil
	}
	if len(l.files) == 0 {
		return nil
	}
	// First, or a node that is killed in between would copy it again.
	l.state.Next = l.next
	if err := l.saveState(); err != nil {
		return err
	}
	for len(l.files) > 0 {
		if err := os.Remove(l.filePath(l.files[0].first)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		l.files = l.files[1:]
	}
	return nil
}

// of returns the log of a sandbox. Without create it is nil when there is none.
func (s *logStore) of(id string, create bool) *sandboxLog {
	if s == nil || !validRecordID(id) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.logs[id]
	if l == nil {
		if fi, err := os.Lstat(filepath.Join(s.dir, id)); !create && (err != nil || !fi.IsDir()) {
			return nil
		}
		l = &sandboxLog{s: s, id: id}
		s.logs[id] = l
	}
	return l
}

func (l *sandboxLog) path(name string) string { return filepath.Join(l.s.dir, l.id, name) }

func (l *sandboxLog) filePath(first uint64) string {
	return l.path(fmt.Sprintf("%020d%s", first, logFileSuffix))
}

// open finds out what there is. Caller holds l.mu, as for the rest here.
func (l *sandboxLog) open() error {
	if l.ready {
		return nil
	}
	l.files, l.next, l.state = nil, 1, logState{}
	list, err := os.ReadDir(l.path(""))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range list { // in the order of their numbers
		num, ok := strings.CutSuffix(e.Name(), logFileSuffix)
		first, err := strconv.ParseUint(num, 10, 64)
		if !ok || err != nil || first == 0 || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		l.files = append(l.files, logFile{first, fi.Size()})
	}
	if n := len(l.files); n > 0 {
		last := &l.files[n-1]
		f, err := os.OpenFile(l.filePath(last.first), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		end, next := int64(0), last.first
		_ = eachFrame(f, last.first, func(num uint64, body []byte) bool {
			end, next = end+logFrame+int64(len(body)), num+1
			return true
		})
		if end < last.size { // cut short
			err = f.Truncate(end)
		}
		f.Close()
		if err != nil {
			return err
		}
		last.size, l.next = end, next
	}
	if b, err := os.ReadFile(l.path(logStateName)); err == nil {
		if json.Unmarshal(b, &l.state) != nil {
			l.state = logState{}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(l.files) == 0 {
		l.next = max(l.next, l.state.Next)
	}
	l.ready = true
	return nil
}

// eachFrame calls f with every whole entry of a file, until it returns false. The
// body is only good during the call.
func eachFrame(r io.Reader, first uint64, f func(num uint64, body []byte) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var head [logFrame]byte
	for want := first; ; want++ {
		if _, err := io.ReadFull(br, head[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		size, num := int(binary.BigEndian.Uint32(head[:4])), binary.BigEndian.Uint64(head[4:])
		if size > maxLogFrame || num != want {
			return errors.New("the log is damaged")
		}
		body, err := br.Peek(min(size, br.Size()))
		if size > br.Size() {
			body = make([]byte, size)
			_, err = io.ReadFull(br, body)
		}
		if err != nil {
			return err // the last one, cut short
		}
		if !f(num, body) {
			return nil
		}
		if size <= br.Size() {
			_, _ = br.Discard(size)
		}
	}
}

// about is what an entry is authenticated with: it can't pass for another one.
func (l *sandboxLog) about(num uint64) string { return l.id + "/" + strconv.FormatUint(num, 10) }

// append writes entries, and then that the guest goes on from cursor. After an
// error all of it is to be written again, and none of it is there. It returns how
// many bytes went to the disk.
func (l *sandboxLog) append(entries []proto.LogEntry, cursor string) (size int64, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.open(); err != nil {
		return 0, err
	}
	if !l.state.Gone.IsZero() {
		return 0, nil // it went while they were read
	}
	if len(entries) == 0 && len(l.files) == 0 && l.state.Next == 0 {
		// No directory for a sandbox that prints nothing.
		l.state.Cursor, l.state.Skip = cursor, false
		return 0, nil
	}
	state, undo := l.state, l.undo()
	if len(entries) > 0 {
		if size, err = l.write(entries); err != nil {
			undo()
			return size, err
		}
	}
	if l.state.Cursor == cursor && !l.state.Skip {
		return size, nil
	}
	l.state.Cursor, l.state.Skip = cursor, false
	if err := l.saveState(); err != nil {
		l.state = state
		undo()
		return size, err
	}
	return size + int64(len(cursor)), nil
}

// undo returns what takes away the entries that are written from now on. Older ones
// that were deleted to make room for them stay gone.
func (l *sandboxLog) undo() func() {
	next, size := l.next, int64(0)
	if n := len(l.files); n > 0 {
		size = l.files[n-1].size
	}
	return func() {
		l.close()
		for n := len(l.files); n > 0 && l.files[n-1].first >= next; n-- {
			_ = os.Remove(l.filePath(l.files[n-1].first))
			l.files = l.files[:n-1]
		}
		if n := len(l.files); n > 0 {
			_ = os.Truncate(l.filePath(l.files[n-1].first), size)
			l.files[n-1].size = size
		}
		l.next = next
	}
}

func (l *sandboxLog) write(entries []proto.LogEntry) (size int64, err error) {
	key, err := l.s.key()
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(l.path(""), 0o700); err != nil {
		return 0, err
	}
	for len(entries) > 0 {
		if err := l.room(); err != nil {
			return size, err
		}
		// As many as go in the file, in one write.
		last := &l.files[len(l.files)-1]
		var buf []byte
		num := l.next
		for len(entries) > 0 && (len(buf) == 0 || last.size+int64(len(buf)) < l.s.size/logFiles) {
			plain, err := json.Marshal(entries[0])
			if err != nil {
				return size, err
			}
			body, err := sealWith(key, logHeader, l.about(num), plain)
			if err != nil {
				return size, err
			}
			body = body[len(logHeader):] // the same in all of them
			if len(body) > maxLogFrame {
				return size, errors.New("an entry is too long")
			}
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(body)))
			buf = binary.BigEndian.AppendUint64(buf, num)
			buf = append(buf, body...)
			entries, num = entries[1:], num+1
		}
		size += int64(len(buf))
		if _, err := l.f.WriteAt(buf, last.size); err != nil {
			return size, err
		}
		last.size += int64(len(buf))
		l.next = num
	}
	return size, nil
}

// room leaves l.f open on a file with room, and deletes the oldest ones for it.
func (l *sandboxLog) room() error {
	full := l.s.size / logFiles
	if n := len(l.files); n > 0 && l.files[n-1].size < full {
		if l.f == nil {
			f, err := os.OpenFile(l.filePath(l.files[n-1].first), os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			l.f = f
		}
		return nil
	}
	l.close()
	total := int64(0)
	for _, f := range l.files {
		total += f.size
	}
	for len(l.files) > 0 && total+full > l.s.size {
		if err := os.Remove(l.filePath(l.files[0].first)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		total -= l.files[0].size
		l.files = l.files[1:]
	}
	f, err := os.OpenFile(l.filePath(l.next), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	l.f, l.files = f, append(l.files, logFile{first: l.next})
	return nil
}

func (l *sandboxLog) close() {
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
}

func (l *sandboxLog) saveState() error {
	b, err := json.Marshal(l.state)
	if err != nil {
		return err
	}
	tmp := l.path(logStateName + ".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path(logStateName))
}

// from is where the guest is to go on.
func (l *sandboxLog) from() (cursor string, skip bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.open(); err != nil {
		return "", false, err
	}
	return l.state.Cursor, l.state.Skip, nil
}

// restart has the sandbox go on in the same log: with skip, without what its guest
// has from before now. One that was gone is back.
func (l *sandboxLog) restart(skip bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.open(); err != nil {
		return err
	}
	if !skip && l.state.Gone.IsZero() {
		return nil
	}
	l.state.Gone = time.Time{}
	if skip {
		l.state.Cursor, l.state.Skip = "", true
	}
	if len(l.files) == 0 {
		return nil // there may be no directory, and this process remembers it
	}
	return l.saveState()
}

// gone notes when a sandbox went. Its log stays for a while.
func (s *logStore) gone(id string, now time.Time) {
	l := s.of(id, false)
	if l == nil {
		return
	}
	err := func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.close()
		if err := l.open(); err != nil {
			return err
		}
		if !l.state.Gone.IsZero() {
			return nil
		}
		l.state = logState{Gone: now.UTC()}
		if len(l.files) == 0 {
			return nil
		}
		return l.saveState()
	}()
	if err != nil {
		s.log.Warn("the log of a sandbox that is gone", "sandbox", id, "err", err)
	}
	if s.keep <= 0 {
		s.prune(now)
	}
}

// prune deletes the logs of sandboxes that are gone for longer than s.keep, and
// the oldest of the others while they take too much together.
func (s *logStore) prune(now time.Time) { s.pruneTo(now, maxGoneLogs) }

func (s *logStore) pruneTo(now time.Time, most int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type left struct {
		l    *sandboxLog
		at   time.Time
		size int64
	}
	var all []left
	total := int64(0)
	for _, l := range s.logs {
		if !l.mu.TryLock() {
			continue // it is in use, and there is a next time
		}
		if at := l.state.Gone; !at.IsZero() {
			x := left{l: l, at: at}
			for _, f := range l.files {
				x.size += f.size
			}
			total += x.size
			all = append(all, x)
		}
		l.mu.Unlock()
	}
	slices.SortFunc(all, func(a, b left) int { return a.at.Compare(b.at) })
	for _, x := range all {
		// A clock that was set back doesn't keep them for ever.
		if age := now.Sub(x.at); x.size > 0 && s.keep > 0 && age < s.keep && age > -s.keep && total <= most {
			continue
		}
		x.l.mu.Lock()
		if x.l.state.Gone.IsZero() { // it is back
			x.l.mu.Unlock()
			continue
		}
		err := os.RemoveAll(x.l.path(""))
		x.l.files = nil // who still has it finds nothing, and writes nothing
		x.l.mu.Unlock()
		if err != nil {
			s.log.Warn("the log of a sandbox that is gone can't be deleted", "sandbox", x.l.id, "err", err)
			continue
		}
		total -= x.size
		delete(s.logs, x.l.id)
	}
}

// closeAll closes the files. What is written later opens them again.
func (s *logStore) closeAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.logs {
		l.mu.Lock()
		l.close()
		l.mu.Unlock()
	}
}

// noCursor asks for the newest entries.
const noCursor = math.MaxUint64

// read returns at most limit entries after a number, or the newest ones.
func (l *sandboxLog) read(after uint64, limit int) (*proto.LogPage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.open(); err != nil {
		return nil, err
	}
	page := &proto.LogPage{Entries: []proto.LogEntry{}, Ended: !l.state.Gone.IsZero()}
	last, before := l.next-1, l.next-1 // before the oldest entry there is
	if len(l.files) > 0 {
		before = l.files[0].first - 1
	}
	switch {
	case after == noCursor:
		after = max(before, last-min(uint64(limit), last))
	case after > last: // the cursor of a log that is no more
		after, page.Missed = before, true
	case after < before:
		page.Missed = after > 0
		after = before
	}
	size := 0
	for i, file := range l.files {
		if i+1 < len(l.files) && l.files[i+1].first <= after+1 {
			continue
		}
		if len(page.Entries) == limit || size >= maxLogPage {
			break
		}
		if err := l.readFile(file, func(num uint64, body []byte) (bool, error) {
			if num <= after {
				return true, nil
			}
			e, err := l.entry(num, body)
			if err != nil {
				return false, err
			}
			page.Entries = append(page.Entries, *e)
			after = num
			size += len(body)
			return len(page.Entries) < limit && size < maxLogPage, nil
		}); err != nil {
			return nil, err
		}
	}
	page.Cursor, page.More = strconv.FormatUint(after, 10), after < last
	return page, nil
}

func (l *sandboxLog) readFile(file logFile, f func(num uint64, body []byte) (bool, error)) error {
	r, err := os.Open(l.filePath(file.first))
	if err != nil {
		return err
	}
	defer r.Close()
	var ferr error
	err = eachFrame(io.LimitReader(r, file.size), file.first, func(num uint64, body []byte) bool {
		var on bool
		on, ferr = f(num, body)
		return on && ferr == nil
	})
	return errors.Join(ferr, err)
}

func (l *sandboxLog) entry(num uint64, body []byte) (*proto.LogEntry, error) {
	key, err := l.s.key()
	if err != nil {
		return nil, err
	}
	plain, err := unsealWith(key, logHeader, l.about(num), append([]byte(logHeader), body...))
	if err != nil {
		return nil, err
	}
	e := &proto.LogEntry{}
	if err := json.Unmarshal(plain, e); err != nil {
		return nil, errors.New("an entry of the log makes no sense")
	}
	e.Cursor = strconv.FormatUint(num, 10)
	return e, nil
}

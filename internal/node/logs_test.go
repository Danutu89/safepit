package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

func newTestLogs(t *testing.T, dir string, size int64, keep time.Duration) *logStore {
	t.Helper()
	key := bytes.Repeat([]byte{7}, 32)
	return newLogStore(dir, size, keep, func(bool) ([]byte, error) { return key, nil }, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func logEntry(text string) proto.LogEntry {
	return proto.LogEntry{Time: time.Unix(1, 0).UTC(), Source: proto.LogExec, PID: 5, Text: text}
}

func mustAppend(t *testing.T, l *sandboxLog, cursor string, texts ...string) {
	t.Helper()
	var es []proto.LogEntry
	for _, x := range texts {
		es = append(es, logEntry(x))
	}
	if _, err := l.append(es, cursor); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, l *sandboxLog, after uint64, limit int) *proto.LogPage {
	t.Helper()
	p, err := l.read(after, limit)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func texts(p *proto.LogPage) string {
	var b strings.Builder
	for _, e := range p.Entries {
		b.WriteString(e.Text)
	}
	return b.String()
}

func TestLogStorePages(t *testing.T) {
	dir := t.TempDir()
	s := newTestLogs(t, dir, MinLogSize, time.Hour)
	l := s.of("sb1", true)
	mustAppend(t, l, "c0") // nothing was printed: no directory
	if _, err := os.Stat(filepath.Join(dir, "logs")); !os.IsNotExist(err) {
		t.Fatalf("a quiet sandbox has a directory: %v", err)
	}
	mustAppend(t, l, "c1", "a", "b", "c")
	mustAppend(t, l, "c2", "d", "hush-hush")
	check := func(l *sandboxLog) {
		t.Helper()
		for _, x := range []struct {
			after        uint64
			limit        int
			want, cursor string
			more, missed bool
		}{
			{noCursor, 2, "dhush-hush", "5", false, false},
			{noCursor, 100, "abcdhush-hush", "5", false, false},
			{0, 2, "ab", "2", true, false},
			{2, 2, "cd", "4", true, false},
			{4, 9, "hush-hush", "5", false, false},
			{5, 9, "", "5", false, false},
			{77, 1, "a", "1", true, true}, // of a log that is no more
		} {
			p := mustRead(t, l, x.after, x.limit)
			if texts(p) != x.want || p.Cursor != x.cursor || p.More != x.more || p.Missed != x.missed || p.Ended {
				t.Errorf("after %d, %d: %+v", x.after, x.limit, p)
			}
		}
		if e := mustRead(t, l, 0, 1).Entries[0]; e.Cursor != "1" || e.PID != 5 || e.Source != "exec" || !e.Time.Equal(time.Unix(1, 0)) {
			t.Errorf("entry: %+v", e)
		}
	}
	check(l)
	s.closeAll()

	// The next process, after one that was cut off while it wrote.
	file := filepath.Join(dir, "logs", "sb1", fmt.Sprintf("%020d.log", 1))
	whole, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(whole, []byte("hush")) {
		t.Error("the log is readable on the disk")
	}
	for _, junk := range [][]byte{{0, 0}, whole[:logFrame+3], bytes.Repeat([]byte{0xff}, 40)} {
		if err := os.WriteFile(file, append(bytes.Clone(whole), junk...), 0o600); err != nil {
			t.Fatal(err)
		}
		l = newTestLogs(t, dir, MinLogSize, time.Hour).of("sb1", false)
		check(l)
		if cur, skip, err := l.from(); cur != "c2" || skip || err != nil {
			t.Errorf("the guest goes on from %q, %v, %v", cur, skip, err)
		}
	}
	mustAppend(t, l, "c3", "e")
	if p := mustRead(t, l, 5, 9); texts(p) != "e" || p.Cursor != "6" {
		t.Errorf("after the cut: %+v", p)
	}
	l.close()

	// Another sandbox's log, or a changed one, is not taken for it.
	if err := os.Rename(filepath.Join(dir, "logs", "sb1"), filepath.Join(dir, "logs", "sb2")); err != nil {
		t.Fatal(err)
	}
	if _, err := newTestLogs(t, dir, MinLogSize, time.Hour).of("sb2", false).read(0, 9); err == nil {
		t.Error("the log of another sandbox was read")
	}
}

func dirSize(t *testing.T, dir string) (size int64) {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		size += fi.Size()
	}
	return size
}

// However much is printed, the files stay within the limit, and the end is there.
func TestLogStoreIsBounded(t *testing.T) {
	dir := t.TempDir()
	const limit = MinLogSize
	s := newTestLogs(t, dir, limit, time.Hour)
	l := s.of("sb1", true)
	// Text that takes the most room as JSON.
	big := strings.Repeat("\x01", maxLogText)
	n := 0
	for range 40 {
		mustAppend(t, l, strconv.Itoa(n), big, strconv.Itoa(n))
		n++
		if size := dirSize(t, l.path("")); size > limit+maxLogFrame+4<<10 {
			t.Fatalf("%d bytes on the disk, the limit is %d", size, limit)
		}
	}
	if size := dirSize(t, l.path("")); size < limit/2 {
		t.Errorf("only %d bytes are left", size)
	}
	p := mustRead(t, l, noCursor, 1)
	if texts(p) != "39" || p.Cursor != "80" {
		t.Errorf("the last one: %.50q %s", texts(p), p.Cursor)
	}
	p = mustRead(t, l, 1, proto.MaxLogEntries)
	if !p.Missed {
		t.Errorf("from the first one on: missed %v", p.Missed)
	}
	// All of the pages together have every entry that is left, once.
	first, _ := strconv.Atoi(p.Entries[0].Cursor)
	for want, after := first, uint64(first-1); ; {
		p = mustRead(t, l, after, 3)
		for _, e := range p.Entries {
			if e.Cursor != strconv.Itoa(want) {
				t.Fatalf("entry %s, want %d", e.Cursor, want)
			}
			want++
		}
		if after, _ = strconv.ParseUint(p.Cursor, 10, 64); !p.More {
			if want != 81 || p.Missed {
				t.Errorf("ended before %d", want)
			}
			break
		}
	}
}

func TestLogStoreForgetsWhatIsGone(t *testing.T) {
	dir := t.TempDir()
	s := newTestLogs(t, dir, MinLogSize, time.Hour)
	now := time.Now()
	for i, id := range []string{"old", "mid", "new", "live"} {
		mustAppend(t, s.of(id, true), "c", strings.Repeat(id, 100))
		if id != "live" {
			s.gone(id, now.Add(time.Duration(i-3)*25*time.Minute))
		}
	}
	mustAppend(t, s.of("new", false), "c", "too late")
	left := func(want ...string) {
		t.Helper()
		var got []string
		list, _ := os.ReadDir(filepath.Join(dir, "logs"))
		for _, e := range list {
			got = append(got, e.Name())
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("left %v, want %v", got, want)
		}
	}
	s.prune(now)
	left("live", "mid", "new")
	if p := mustRead(t, s.of("new", false), 0, 9); !p.Ended || len(p.Entries) != 1 {
		t.Errorf("of one that is gone: %+v", p)
	}
	// The next process knows too, and doesn't begin to count again.
	s = newTestLogs(t, dir, MinLogSize, time.Hour)
	s.find(func(id string) bool { return id == "live" })
	s.prune(now.Add(20 * time.Minute))
	left("live", "new")
	// Too much of it goes before its time.
	s.pruneTo(now, 100)
	left("live")
	// One that comes back under the same id goes on with its log.
	s.gone("live", now)
	if err := s.of("live", true).restart(false); err != nil {
		t.Fatal(err)
	}
	s.prune(now.Add(48 * time.Hour))
	left("live")
	// Without a retention it goes at once.
	s.keep = 0
	s.gone("live", now)
	left()
	if s.of("live", false) != nil || s.of("../x", true) != nil || s.of("a/b", true) != nil {
		t.Error("a log that isn't there")
	}
}

func TestLogRate(t *testing.T) {
	var r rate
	now := time.Now()
	take := func(n int) time.Duration { return r.take(n, 100, 1000, now).Round(time.Millisecond) }
	if d := take(1000); d != 0 {
		t.Errorf("a burst waits %s", d)
	}
	if d := take(50); d != 500*time.Millisecond {
		t.Errorf("then %s", d)
	}
	now = now.Add(time.Hour)
	if d := take(1100); d != time.Second {
		t.Errorf("after a quiet hour %s", d)
	}
}

func TestLogEntries(t *testing.T) {
	now := time.Now()
	long := strings.Repeat("é", maxLogText) + "\n" + strings.Repeat("x\n", 100)
	got := logEntries(proto.GuestLogPart{Source: "start.d/a\x1b\n" + strings.Repeat("b", 500), PID: -3, Lost: 7, Data: []byte(long + "\xff")}, now)
	all := ""
	for i, e := range got {
		if len(e.Text) > maxLogText || !utf8.ValidString(e.Text) || strings.HasPrefix(e.Text, "\ufffd") || (e.Lost != 0) != (i == 0) || e.PID != 0 {
			t.Errorf("entry %d: %d bytes, lost %d, pid %d", i, len(e.Text), e.Lost, e.PID)
		}
		if !strings.HasPrefix(e.Source, "start.d/a??bb") || len(e.Source) != maxLogSource {
			t.Errorf("source %q", e.Source)
		}
		all += e.Text
	}
	if all != long+"\ufffd" {
		t.Error("the entries together are not the text")
	}
}

// ---- With a guest ----

func newLogNode(t *testing.T, cfg Config) (*Node, *hookRuntime) {
	t.Helper()
	cfg.StateDir, cfg.LogSize = t.TempDir(), MinLogSize
	if cfg.LogRetention == 0 {
		cfg.LogRetention = time.Hour
	}
	n, rt := newHookNode(t, cfg)
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	return n, rt
}

func background(t *testing.T, n *Node, id, shell string) {
	t.Helper()
	if w := guestExec(t, n, id, proto.ExecRequest{Shell: shell, Background: true}, ""); w.Code != http.StatusOK {
		t.Fatalf("exec: %d %s", w.Code, w.Body)
	}
}

func logText(t *testing.T, n *Node, id string) string {
	t.Helper()
	p, err := n.Logs(id, 0, proto.MaxLogEntries)
	if err != nil {
		t.Fatal(err)
	}
	return texts(p)
}

func waitLog(t *testing.T, n *Node, id, want string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(logText(t, n, id), want); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the log never had %q: %q", want, logText(t, n, id))
		}
	}
}

func TestLogsOutliveTheSandbox(t *testing.T) {
	n, _ := newLogNode(t, Config{})
	e, _ := n.get("sb1")
	if got := logText(t, n, "sb1"); got != "" {
		t.Errorf("before anything ran: %q", got)
	}
	background(t, n, "sb1", "echo up; echo oops >&2; exit 3")
	waitLog(t, n, "sb1", "up\noops\n")
	e.lastActive.Store(1)
	time.Sleep(3 * logPause) // it goes on asking, and that isn't activity
	if e.lastActive.Load() != 1 {
		t.Error("reading the logs was activity")
	}

	// The last words before a pause and a delete, with no time to be copied.
	background(t, n, "sb1", "echo before the pause; sleep 60")
	time.Sleep(50 * time.Millisecond)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := logText(t, n, "sb1"); got != "up\noops\nbefore the pause\n" {
		t.Errorf("paused: %q", got)
	}
	if st := e.state.get(); st != proto.StatePaused {
		t.Errorf("reading the logs made it %s", st)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	background(t, n, "sb1", "echo after it")
	waitLog(t, n, "sb1", "after it\n")
	background(t, n, "sb1", "echo last words")
	time.Sleep(50 * time.Millisecond)
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := logText(t, n, "sb1"); got != "up\noops\nbefore the pause\nafter it\nlast words\n" {
		t.Errorf("destroyed: %q", got)
	}
	if p, err := n.Logs("sb1", noCursor, 1); err != nil || !p.Ended {
		t.Errorf("%+v, %v", p, err)
	}
	if _, err := n.Logs("sb2", 0, 1); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("unknown sandbox: %v", err)
	}
}

func TestLogsRoute(t *testing.T) {
	n, _ := newLogNode(t, Config{})
	n.SetToken("")
	for path, want := range map[string]int{
		"sb1/logs": 200, "sb1/logs?after=0&limit=1000": 200, "sb1/logs?after=-1": 400, "sb1/logs?after=x": 400,
		"sb1/logs?limit=0": 400, "sb1/logs?limit=1001": 400, "sb9/logs": 404, "..%2Fx/logs": 404,
	} {
		if w := call(n, "GET", "sandboxes/"+path); w.Code != want {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	off, _ := newHistoryNode(t, Config{StateDir: t.TempDir()})
	off.SetToken("")
	if w := call(off, "GET", "sandboxes/sb1/logs"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "sandbox-log-size") {
		t.Errorf("a node without logs: %d %s", w.Code, w.Body)
	}
}

// An agent that doesn't answer, or answers nonsense, costs a moment and no more.
func TestLogsOfABadGuest(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"old":    http.NotFound,
		"silent": func(_ http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() },
		"huge": func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"cursor":"`+strings.Repeat("x", 4<<20))
		},
		"cursor": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"cursor":"%s","parts":[]}`, strings.Repeat("x", maxLogCursor+1))
		},
		"endless": func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"cursor":"","parts":[],"more":true}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rt := &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}
			rt.wrap = func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/v1/logs/read" {
						answer(w, r)
						return
					}
					h.ServeHTTP(w, r)
				})
			}
			n := New(Config{ID: "n1", Runtime: rt, StateDir: t.TempDir(), LogSize: MinLogSize, LogRetention: time.Hour, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			t.Cleanup(func() { n.Close() })
			mustCreate(t, n, "sb1")
			time.Sleep(20 * time.Millisecond)
			at := time.Now()
			if _, err := n.Pause(context.Background(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if err := n.Destroy(context.Background(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(at); took > lastLogTime+3*time.Second {
				t.Errorf("a pause and a delete took %s", took)
			}
		})
	}
}

// A snapshot of a running VM may leave the open request without an answer.
func TestLogsAfterASnapshotAskAgain(t *testing.T) {
	asked, left := make(chan struct{}, 9), make(chan struct{}, 9)
	rt := &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}
	rt.wrap = func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/logs/read" {
				io.Copy(io.Discard, r.Body)
				asked <- struct{}{}
				<-r.Context().Done()
				left <- struct{}{}
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	n := New(Config{ID: "n1", Runtime: rt, StateDir: t.TempDir(), LogSize: MinLogSize, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { n.Close() })
	mustCreate(t, n, "sb1")
	wait := func(c chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(10 * time.Second):
			t.Fatal(what)
		}
	}
	wait(asked, "the guest was never asked")
	e, _ := n.get("sb1")
	e.op.Lock()
	n.newConns(e)
	e.op.Unlock()
	wait(left, "the old request is still open")
	wait(asked, "the guest was not asked again")
}

// A program that never stops printing neither fills the disk nor holds up a delete.
func TestLogsOfANoisyProgram(t *testing.T) {
	n, _ := newLogNode(t, Config{})
	dir := filepath.Join(n.cfg.StateDir, "logs", "sb1")
	background(t, n, "sb1", "yes 'a line that is printed all the time'")
	waitLog(t, n, "sb1", "all the time")
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		if size := dirSize(t, dir); size > MinLogSize+maxLogFrame+4<<10 {
			t.Fatalf("%d bytes on the disk", size)
		}
	}
	n.logRate.mu.Lock()
	rated := !n.logRate.free.IsZero()
	n.logRate.mu.Unlock()
	if !rated {
		t.Error("what was copied doesn't count for the node")
	}
	at := time.Now()
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(at); took > lastLogTime+5*time.Second {
		t.Errorf("the delete took %s", took)
	}
	if p, err := n.Logs("sb1", noCursor, 1); err != nil || !p.Ended || len(p.Entries) != 1 {
		t.Errorf("%+v, %v", p, err)
	}
}

// The next process of the node has the logs of the one before it.
func TestLogsOutliveTheNode(t *testing.T) {
	disk := t.TempDir()
	cfg := Config{StateDir: disk, HibernateAfter: time.Nanosecond, LogSize: MinLogSize, LogRetention: time.Hour}
	n, rt := newHookNode(t, cfg)
	n.SetToken("tok")
	mustCreate(t, n, "sleeps")
	mustCreate(t, n, "ends")
	for _, id := range []string{"sleeps", "ends"} {
		background(t, n, id, "echo from "+id)
		waitLog(t, n, id, "from "+id)
	}
	if _, err := n.Pause(t.Context(), "sleeps"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	if e, _ := n.get("sleeps"); e.state.get() != proto.StateHibernated {
		t.Fatalf("it is %s", e.state.get())
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.ID, cfg.Runtime, cfg.Snapshots, cfg.Logger = "n1", rt, n.cfg.Snapshots, n.log
	n = New(cfg)
	t.Cleanup(func() { n.Close() })
	for id, ended := range map[string]bool{"sleeps": false, "ends": true} {
		p, err := n.Logs(id, 0, 9)
		if err != nil || texts(p) != "from "+id+"\n" || p.Ended != ended {
			t.Errorf("%s: %+v, %v", id, p, err)
		}
	}
}

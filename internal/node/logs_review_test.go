package node

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// newAnsweringNode has a sandbox whose guest answers each question for its logs with
// what answer returns.
func newAnsweringNode(t *testing.T, answer func() proto.GuestLogs) *Node {
	t.Helper()
	rt := &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}
	rt.wrap = func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/logs/read" {
				h.ServeHTTP(w, r)
				return
			}
			io.Copy(io.Discard, r.Body)
			json.NewEncoder(w).Encode(answer())
		})
	}
	n := New(Config{ID: "n1", Runtime: rt, StateDir: t.TempDir(), LogSize: 10 << 20, LogRetention: time.Hour, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { n.Close() })
	mustCreate(t, n, "sb1")
	return n
}

func logsOnDisk(t *testing.T, n *Node, id string) (size int64) {
	t.Helper()
	dir := filepath.Join(n.cfg.StateDir, "logs", id)
	if _, err := os.Stat(dir); err != nil {
		return 0
	}
	return dirSize(t, dir)
}

// Many tiny parts cost far more than the bytes in them.
func TestTinyLogPartsAreLimited(t *testing.T) {
	parts := func(n int) []proto.GuestLogPart {
		ps := make([]proto.GuestLogPart, n)
		for i := range ps {
			ps[i] = proto.GuestLogPart{Data: []byte("x")}
		}
		return ps
	}
	var asked atomic.Int64
	n := newAnsweringNode(t, func() proto.GuestLogs { asked.Add(1); return proto.GuestLogs{Cursor: "c", Parts: parts(20000)} })
	time.Sleep(500 * time.Millisecond)
	if size := logsOnDisk(t, n, "sb1"); size != 0 || asked.Load() == 0 {
		t.Errorf("an answer of 20000 parts left %d bytes, asked %d times", size, asked.Load())
	}

	n = newAnsweringNode(t, func() proto.GuestLogs { return proto.GuestLogs{Cursor: "c", Parts: parts(256), More: true} })
	time.Sleep(time.Second)
	size := logsOnDisk(t, n, "sb1")
	e, _ := n.get("sb1")
	e.logs.stop()
	e.logs.rate.mu.Lock()
	charged := int64(e.logs.rate.free.Sub(time.Now().Add(-logBurst*time.Second/logPerSandbox)).Seconds() * logPerSandbox)
	e.logs.rate.mu.Unlock()
	if size == 0 || charged < size*2/3 { // some was paid off meanwhile
		t.Errorf("%d bytes on the disk were charged as %d", size, charged)
	}
}

// Pausing and resuming doesn't get around the limit of a sandbox.
func TestPausesDoNotEscapeTheLogRate(t *testing.T) {
	text := []byte(strings.Repeat("a line of the log\n", 200<<10/18))
	var sent atomic.Int64
	n := newAnsweringNode(t, func() proto.GuestLogs {
		sent.Add(int64(len(text)))
		return proto.GuestLogs{Cursor: "c", Parts: []proto.GuestLogPart{{Data: text}}, More: true}
	})
	at := time.Now()
	for time.Since(at) < 4*time.Second {
		if _, err := n.Pause(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
		if _, err := n.Resume(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
	}
	// The burst, what has flowed since, and a last look with an answer over it.
	most := int64(logBurst) + int64(time.Since(at).Seconds()*logPerSandbox) + 3<<20
	if got := sent.Load(); got > most {
		t.Errorf("%d MiB were copied, at most %d MiB may be", got>>20, most>>20)
	}
}

func TestLogsOffForgetsWhatIsStored(t *testing.T) {
	for name, tc := range map[string]struct {
		size   int64
		broken bool
		left   string
	}{
		"size 0":         {0, false, ""},
		"broken records": {MinLogSize, true, "live recent"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := newTestLogs(t, dir, MinLogSize, time.Hour)
			for _, id := range []string{"live", "old", "recent"} {
				mustAppend(t, s.of(id, true), "c", "x")
			}
			s.gone("old", time.Now().Add(-2*time.Hour))
			s.gone("recent", time.Now())
			s.closeAll()
			if tc.broken { // there is a record, and the key can't be read
				if err := os.MkdirAll(filepath.Join(dir, recordsDirName), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, recordsDirName, "live.rec"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(dir, recordsKeyName), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			n, _ := newHookNode(t, Config{StateDir: dir, LogSize: tc.size, LogRetention: time.Hour})
			if tc.broken != (n.records.err != nil) {
				t.Fatalf("records: %v", n.records.err)
			}
			var got []string
			list, _ := os.ReadDir(filepath.Join(dir, "logs"))
			for _, e := range list {
				got = append(got, e.Name())
			}
			if strings.Join(got, " ") != tc.left {
				t.Errorf("left %v, want %q", got, tc.left)
			}
		})
	}
}

// A write that fails half way is done again as a whole, not on top of the first half.
func TestLogStoreWritesAgainWithoutRepeating(t *testing.T) {
	dir := t.TempDir()
	s := newTestLogs(t, dir, MinLogSize, time.Hour)
	l := s.of("sb1", true)
	mustAppend(t, l, "c0", "first")
	var es []proto.LogEntry
	for range 25 { // more than one file takes
		es = append(es, logEntry(strings.Repeat("x", maxLogText)))
	}
	// Where the next file goes is a directory.
	fails := 0
	for num := uint64(3); num < 27; num++ {
		if err := os.Mkdir(l.filePath(num), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.append(es, "c1"); err != nil {
		fails++
	}
	for num := uint64(3); num < 27; num++ {
		if err := os.Remove(l.filePath(num)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.append(es, "c1"); err != nil || fails != 1 {
		t.Fatal(fails, err)
	}
	for _, l := range []*sandboxLog{l, newTestLogs(t, dir, MinLogSize, time.Hour).of("sb1", false)} {
		if p := mustRead(t, l, 0, 1000); len(p.Entries) != 26 || p.Cursor != "26" {
			t.Errorf("%d entries, want 26", len(p.Entries))
		}
	}
}

// Deleting the log of a sandbox leaves nothing of it, and doesn't bring it back.
func TestClearLogs(t *testing.T) {
	n, _ := newLogNode(t, Config{})
	if w := call(n, "DELETE", "sandboxes/sb1/logs"); w.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", w.Code)
	}
	background(t, n, "sb1", "echo hush")
	waitLog(t, n, "sb1", "hush")
	last := mustRead(t, n.logs.of("sb1", false), noCursor, 1).Cursor
	if err := n.ClearLogs("sb1"); err != nil {
		t.Fatal(err)
	}
	if got := logText(t, n, "sb1"); got != "" {
		t.Errorf("it still has %q", got)
	}
	// Another process that opens it goes on from the same place.
	again := newTestLogs(t, n.cfg.StateDir, MinLogSize, time.Hour).of("sb1", false)
	if cur, _, err := again.from(); err != nil || cur == "" || mustRead(t, again, noCursor, 1).Cursor != last {
		t.Errorf("after a restart: cursor %q, %v", cur, err)
	}
	background(t, n, "sb1", "echo later")
	waitLog(t, n, "sb1", "later")
	if got := logText(t, n, "sb1"); got != "later\n" {
		t.Errorf("then %q", got)
	}
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := n.ClearLogs("sb1"); err != nil || logsOnDisk(t, n, "sb1") != 0 {
		t.Errorf("of one that is gone: %v", err)
	}
	if err := n.ClearLogs("sb1"); err == nil {
		t.Error("deleted twice")
	}
}

//go:build unix

package guest

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

type logFixture struct {
	t     *testing.T
	s     *Server
	c     *Client
	state string
}

// newLogFixture is an agent with limits a test reaches in a moment.
func newLogFixture(t *testing.T, limits logLimits) *logFixture {
	t.Helper()
	x := &logFixture{t: t, state: t.TempDir()}
	s, err := New(Config{Root: t.TempDir(), StateDir: x.state})
	if err != nil {
		t.Fatal(err)
	}
	s.logLimits = limits
	srv := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() { srv.Close(); s.Close() })
	x.s = s
	x.c = &Client{Base: srv.URL, HTTP: srv.Client()}
	return x
}

// start runs a background command and returns its PID.
func (x *logFixture) start(shell string) int {
	x.t.Helper()
	res, err := x.c.Exec(x.t.Context(), proto.ExecRequest{Shell: shell, Background: true})
	if err != nil || res.PID == 0 {
		x.t.Fatalf("%+v, %v", res, err)
	}
	return res.PID
}

func (x *logFixture) path(pid int) string {
	return filepath.Join(x.state, fmt.Sprintf("proc-%d.log", pid))
}

func (x *logFixture) running(pid int) bool {
	x.s.mu.Lock()
	p := x.s.procs[pid]
	x.s.mu.Unlock()
	return p.snapshot().Running
}

func (x *logFixture) until(what string, ok func() bool) {
	x.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			x.t.Fatalf("not in 20 s: %s", what)
		}
	}
}

func (x *logFixture) exists(pid int) bool {
	_, err := os.Lstat(x.path(pid))
	return err == nil
}

// A log above its limit loses the older output, never the end, and what is
// left is whole lines in order. The process does not notice.
func TestBackgroundLogKeepsItsEnd(t *testing.T) {
	limits := logLimits{size: 256 << 10, keep: 128 << 10, finished: 16, grace: time.Minute}
	x := newLogFixture(t, limits)
	// 6 MB in steps, so that the log is cut while it is written.
	const lines = 60000
	pid := x.start(fmt.Sprintf(`i=0; while [ $i -lt %d ]; do
		seq -f 'line %%07.0f %s' $i $((i+999)); i=$((i+1000)); sleep 0.02; done; echo last`, lines, strings.Repeat("x", 88)))
	biggest := int64(0)
	x.until("the process ends", func() bool {
		if fi, err := os.Stat(x.path(pid)); err == nil {
			biggest = max(biggest, fi.Size())
		}
		return !x.running(pid)
	})
	x.s.checkLogs()
	b, err := os.ReadFile(x.path(pid))
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) > limits.size {
		t.Errorf("the log has %d bytes, the limit is %d", len(b), limits.size)
	}
	if biggest > 3<<20 {
		t.Errorf("the log reached %d bytes of the 6 MB written", biggest)
	}
	rest, ok := strings.CutPrefix(string(b), droppedMark)
	if !ok {
		t.Fatalf("the log starts with %.80q, want the note about what is gone", b)
	}
	got := strings.Split(strings.TrimSuffix(rest, "\n"), "\n")
	if got[len(got)-1] != "last" {
		t.Fatalf("the log ends with %.80q", got[len(got)-1])
	}
	prev := -1
	for _, l := range got[:len(got)-1] {
		num, _, _ := strings.Cut(strings.TrimPrefix(l, "line "), " ")
		n, err := strconv.Atoi(num)
		if err != nil || len(l) != 101 || n <= prev {
			t.Fatalf("after line %d comes %.120q", prev, l)
		}
		prev = n
	}
	if prev != lines-1 {
		t.Errorf("the last line is %d, want %d", prev, lines-1)
	}
}

// The logs of the last processes that ended stay, and so does any that ended a
// moment ago. The list of processes keeps them all.
func TestFinishedLogsAreBounded(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 1 << 20, keep: 1 << 19, finished: 3, grace: 0})
	server := x.start("echo up; exec sleep 60")
	var pids []int
	for i := range 8 {
		pid := x.start(fmt.Sprintf("echo %d", i))
		pids = append(pids, pid)
		x.until("a short process ends", func() bool { return !x.running(pid) })
	}
	x.until("the older logs go", func() bool { return !x.exists(pids[4]) })
	for i, pid := range pids {
		if x.exists(pid) != (i >= 5) {
			t.Errorf("log %d of 8 exists: %v", i, x.exists(pid))
		}
	}
	if b, _ := os.ReadFile(x.path(pids[7])); string(b) != "7\n" {
		t.Errorf("the last log has %q", b)
	}
	if !x.exists(server) {
		t.Error("the log of a running process is gone")
	}
	procs, err := x.c.Procs(t.Context())
	if err != nil || len(procs) != 9 {
		t.Errorf("%d processes listed (%v), want 9", len(procs), err)
	}
}

func TestALogThatJustEndedStays(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 1 << 20, keep: 1 << 19, finished: 1, grace: time.Hour})
	var pids []int
	for range 5 {
		pid := x.start("echo done")
		pids = append(pids, pid)
		x.until("a short process ends", func() bool { return !x.running(pid) })
	}
	x.s.checkLogs()
	for _, pid := range pids {
		if !x.exists(pid) {
			t.Errorf("the log of %d is gone right after its end", pid)
		}
	}
}

// The tests look at the logs next to the agent's own loop.
func TestTwoLooksAtTheLogs(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 1 << 20, keep: 1 << 19, finished: 1, grace: time.Hour})
	pid := x.start("sleep 60")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				x.s.checkLogs()
			}
		}()
	}
	wg.Wait()
	if !x.exists(pid) {
		t.Error("the log of a running process is gone")
	}
}

// A daemon that left the command's process group still writes to its log.
// Deleted, the file would grow where nobody bounds it.
func TestALogStillWrittenToStays(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only looked at on Linux")
	}
	x := newLogFixture(t, logLimits{size: 64 << 10, keep: 32 << 10, finished: 0, grace: 0})
	stop := filepath.Join(t.TempDir(), "stop")
	t.Cleanup(func() { os.WriteFile(stop, nil, 0o600) })
	daemon := x.start(fmt.Sprintf(`setsid sh -c 'while [ ! -e %s ]; do seq 1000; sleep 0.01; done' & sleep 0.2`, stop))
	other := x.start("echo x")
	x.until("the commands end", func() bool { return !x.running(daemon) && !x.running(other) })
	x.until("the log nobody writes to goes", func() bool { return !x.exists(other) })
	for range 5 {
		x.s.checkLogs()
		time.Sleep(20 * time.Millisecond)
	}
	fi, err := os.Stat(x.path(daemon))
	if err != nil {
		t.Fatalf("a daemon writes to a deleted log: %v", err)
	}
	if fi.Size() > 1<<20 {
		t.Errorf("the log of the daemon has %d bytes", fi.Size())
	}
	os.WriteFile(stop, nil, 0o600)
	x.until("the log goes after the daemon", func() bool { x.s.checkLogs(); return !x.exists(daemon) })
}

// Which logs still have a writer is asked once for all, and those stay: the next
// ones go in their place.
func TestManyLogsAreRemovedWithOneLook(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 1 << 20, keep: 1 << 19, finished: 5, grace: time.Minute})
	const n, busy = 20, 2
	var logs []*bgLog
	for i := range n {
		path := x.path(i)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		p := &bgProc{cmdGroup: cmdGroup{gone: true}, endedAt: time.Now().Add(time.Duration(i-n)*time.Second - time.Minute)}
		logs = append(logs, &bgLog{p: p, f: f, path: path})
	}
	x.s.logs = logs
	looks := 0
	x.s.openElsewhere = func(files []*os.File) map[*os.File]bool {
		looks++
		return map[*os.File]bool{logs[0].f: true, logs[1].f: true}
	}
	x.s.checkLogs()
	if looks != 1 {
		t.Errorf("%d looks at every open file for %d logs, want 1", looks, n)
	}
	for i := range n {
		if want := i < busy || i >= n-5+busy; x.exists(i) != want {
			t.Errorf("log %d of %d exists: %v", i, n, !want)
		}
	}
	x.s.checkLogs()
	if looks != 1 {
		t.Error("a look at every open file with no log too many")
	}
}

// Whoever can write to the state directory must not get the agent, which may
// be root, to cut or delete another file.
func TestLogLimitsFollowNoPath(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 1 << 10, keep: 1 << 9, finished: 0, grace: 0})
	victim := filepath.Join(t.TempDir(), "victim")
	want := strings.Repeat("v", 1<<20)
	if err := os.WriteFile(victim, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	pid := x.start("sleep 0.3; echo end")
	if err := os.Remove(x.path(pid)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, x.path(pid)); err != nil {
		t.Fatal(err)
	}
	x.until("the log is let go", func() bool {
		x.s.mu.Lock()
		defer x.s.mu.Unlock()
		return len(x.s.logs) == 0
	})
	if b, err := os.ReadFile(victim); err != nil || string(b) != want {
		t.Errorf("the file has %d bytes now (%v)", len(b), err)
	}
	if !x.exists(pid) {
		t.Error("the agent removed what is not its log")
	}
}

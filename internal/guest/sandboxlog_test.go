//go:build unix

package guest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// logReader reads as the node does, and keeps the text of each source.
type logReader struct {
	t      *testing.T
	c      *Client
	cursor string
	text   map[string]string
	lost   int64
}

func newLogReader(t *testing.T, c *Client) *logReader {
	return &logReader{t: t, c: c, text: map[string]string{}}
}

func (r *logReader) read(req proto.GuestLogsRequest) proto.GuestLogs {
	r.t.Helper()
	req.After = r.cursor
	ctx, cancel := context.WithTimeout(r.t.Context(), 20*time.Second)
	defer cancel()
	res, err := r.c.ReadLogs(ctx, req)
	if err != nil {
		r.t.Fatal(err)
	}
	r.cursor = res.Cursor
	size := 0
	for _, p := range res.Parts {
		r.text[p.Source] += string(p.Data)
		r.lost += p.Lost
		size += len(p.Data)
	}
	if size > maxLogsAnswer {
		r.t.Fatalf("an answer with %d bytes", size)
	}
	return res
}

func (r *logReader) until(source, want string) {
	r.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(r.text[source], want); {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s never had %q: %.300q", source, want, r.text[source])
		}
		r.read(proto.GuestLogsRequest{WaitMs: 1000})
	}
}

func TestReadLogs(t *testing.T) {
	x := newLogFixture(t, defaultLogLimits)
	r := newLogReader(t, x.c)
	if res := r.read(proto.GuestLogsRequest{}); len(res.Parts) != 0 || res.Cursor == "" {
		t.Fatalf("before anything ran: %+v", res)
	}
	go1 := filepath.Join(t.TempDir(), "go")
	before := x.s.Status().LastActivity
	x.start(fmt.Sprintf(`printf 'one\ntw'; until [ -e %s ]; do sleep 0.02; done; echo o; echo err >&2`, go1))
	started := x.s.Status().LastActivity
	r.until(proto.LogExec, "one\ntw")
	if err := os.WriteFile(go1, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.until(proto.LogExec, "err\n")
	if got := r.text[proto.LogExec]; got != "one\ntwo\nerr\n" || r.lost != 0 {
		t.Errorf("read %q, lost %d", got, r.lost)
	}
	if !started.After(before) {
		t.Error("the exec was no activity")
	}
	x.until("the process ends", func() bool { return x.s.runningBackground() == 0 })
	idle := x.s.Status()
	// Nothing new: it waits as long as it was told, and that isn't activity.
	at := time.Now()
	if res := r.read(proto.GuestLogsRequest{WaitMs: 300}); len(res.Parts) != 0 || time.Since(at) < 300*time.Millisecond {
		t.Errorf("after %s: %+v", time.Since(at), res)
	}
	if now := x.s.Status(); now.LastActivity != idle.LastActivity || now.InFlight != 0 {
		t.Errorf("reading was activity: %+v, before %+v", now, idle)
	}
	if _, err := x.c.ReadLogs(t.Context(), proto.GuestLogsRequest{After: "x"}); err == nil {
		t.Error("a cursor that is none was taken")
	}
}

// A character that is printed in two halves is never cut, and one that never gets
// its second half comes in the end.
func TestReadLogsWholeCharacters(t *testing.T) {
	x := newLogFixture(t, defaultLogLimits)
	r := newLogReader(t, x.c)
	pid := x.start(`printf 'a\303'; sleep 0.8; printf '\251b\303'`)
	r.until(proto.LogExec, "a")
	if got := r.text[proto.LogExec]; got != "a" && got != "aéb" {
		t.Errorf("first %q", got)
	}
	x.until("the process ends", func() bool { return !x.running(pid) })
	r.until(proto.LogExec, "aéb\xc3")
}

// What the agent dropped is counted, and none of it is read as something else.
func TestReadLogsOfANoisyProcess(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 128 << 10, keep: 64 << 10, finished: 16, grace: time.Minute})
	r := newLogReader(t, x.c)
	const lines = 60000
	pid := x.start(fmt.Sprintf(`seq -f 'line %%07.0f' 0 %d; sleep 0.5; echo last`, lines-1))
	x.until("the log is cut", func() bool {
		b, _ := os.ReadFile(x.path(pid))
		return strings.HasPrefix(string(b), droppedMark)
	})
	r.until(proto.LogExec, "last\n")
	got := r.text[proto.LogExec]
	if strings.Contains(got, "safepit:") {
		t.Error("the mark of the agent is in it")
	}
	if want := int64(lines*13 + 5); int64(len(got))+r.lost != want {
		// What is written in the instant of a cut is lost uncounted, see dropHead.
		if missing := want - int64(len(got)) - r.lost; missing < 0 || missing > 1<<20 {
			t.Errorf("read %d bytes, lost %d, of %d", len(got), r.lost, want)
		}
	}
	if r.lost == 0 {
		t.Error("nothing was lost")
	}

	// Only the end, for a sandbox that is about to go.
	r = newLogReader(t, x.c)
	r.read(proto.GuestLogsRequest{Behind: 5})
	if got := r.text[proto.LogExec]; got != "last\n" {
		t.Errorf("the last 5 bytes: %q", got)
	}
	// Or nothing of what was before.
	r = newLogReader(t, x.c)
	r.read(proto.GuestLogsRequest{Skip: true, WaitMs: 5000})
	r.read(proto.GuestLogsRequest{})
	if len(r.text) != 0 {
		t.Errorf("after skip: %q", r.text)
	}
}

// However many print, each gets its turn.
func TestReadLogsIsFair(t *testing.T) {
	x := newLogFixture(t, defaultLogLimits)
	x.start(`yes noise | head -c 3000000; echo; sleep 30`)
	x.start(`echo quiet; sleep 30`)
	x.until("both printed", func() bool {
		x.s.checkLogs()
		x.s.checkingLogs.Lock()
		defer x.s.checkingLogs.Unlock()
		return x.s.logs[0].seen > 1<<20 && x.s.logs[1].seen > 0
	})
	r := newLogReader(t, x.c)
	if res := r.read(proto.GuestLogsRequest{}); !res.More || !strings.Contains(r.text[proto.LogExec], "quiet\n") {
		t.Errorf("more %v, %d parts, the quiet one is not in the first answer", res.More, len(res.Parts))
	}
}

// A hook's output is kept, that of the service it leaves running too, and never in
// the log of the agent.
func TestHookOutputIsRead(t *testing.T) {
	hooks := t.TempDir()
	writeHook(t, hooks, "10-app", `echo "starting with $KEY"
(sleep 0.3; echo "crashed: no database"; sleep 0.2) &
`, 0o755)
	writeHook(t, hooks, "20-name", `echo by name > /dev/stdout; echo more`+"\n", 0o755)
	s, c, logs := newHookGuest(t, Config{StartHooksDir: hooks})
	if err := c.SetEnv(t.Context(), map[string]string{"SAFEPIT_SANDBOX_ID": "sb1", "KEY": "hush"}); err != nil {
		t.Fatal(err)
	}
	r := newLogReader(t, c)
	r.until("start.d/10-app", "starting with hush\n")
	r.until("start.d/10-app", "crashed: no database\n")
	r.until("start.d/20-name", "more\n")
	if strings.Contains(logs.String(), "hush") {
		t.Errorf("the agent's log has what a hook printed: %s", logs)
	}

	// A copy of the sandbox begins with what is printed in it, although its files
	// have the output from before.
	if err := c.SetEnv(t.Context(), map[string]string{"SAFEPIT_SANDBOX_ID": "sb2", "KEY": "other"}); err != nil {
		t.Fatal(err)
	}
	r = newLogReader(t, c)
	r.until("start.d/10-app", "crashed: no database\n")
	if got := r.text["start.d/10-app"]; strings.Contains(got, "hush") || strings.Count(got, "crashed") != 1 {
		t.Errorf("the copy has the output of its source: %q", got)
	}
	_ = s
}

// While a service that a hook left running can write, its log is looked at.
func TestLogsOfServicesAreWatched(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("which files a process has open is only known on Linux")
	}
	x := newLogFixture(t, defaultLogLimits)
	pid := x.start(`sleep 3 & echo up`)
	x.until("the shell ends", func() bool { return !x.running(pid) })
	if _, running, held := x.s.checkLogs(); running || !held {
		t.Errorf("running %v, held %v", running, held)
	}
	x.start("true")
	x.until("nothing has the log open", func() bool {
		x.s.checkingLogs.Lock()
		for _, l := range x.s.logs {
			l.heldAt = l.heldAt.Add(-time.Minute)
		}
		x.s.checkingLogs.Unlock()
		_, running, held := x.s.checkLogs()
		return !running && !held
	})
}

// The node refuses an answer with too many parts, so there never is one.
func TestReadLogsOfVeryManyProcesses(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 1 << 20, keep: 1 << 19, finished: 1000, grace: time.Minute})
	const many = proto.MaxGuestLogParts + 20
	for range many {
		f, err := os.CreateTemp(x.state, "x")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("x\n"); err != nil {
			t.Fatal(err)
		}
		x.s.watchLog(&bgLog{p: &bgProc{endedAt: time.Now()}, f: f, path: f.Name(), source: proto.LogExec})
	}
	r := newLogReader(t, x.c)
	if res := r.read(proto.GuestLogsRequest{}); len(res.Parts) != proto.MaxGuestLogParts || !res.More {
		t.Errorf("%d parts, more %v", len(res.Parts), res.More)
	}
	if res := r.read(proto.GuestLogsRequest{}); len(res.Parts) != 20 || res.More {
		t.Errorf("then %d parts, more %v", len(res.Parts), res.More)
	}
}

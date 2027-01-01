package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// guestExec sends an exec the way the gateway does and waits for the answer.
func guestExec(t *testing.T, n *Node, id string, req proto.ExecRequest, accept string) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return guestExecBody(t, n, id, b, accept)
}

func guestExecBody(t *testing.T, n *Node, id string, body []byte, accept string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/internal/v1/sandboxes/"+id+"/guest/v1/exec", bytes.NewReader(body))
	r.Header.Set(proto.HeaderNodeToken, "tok")
	r.Header.Set("Accept", accept)
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, r)
	return w
}

func mustHistory(t *testing.T, n *Node, id string) []proto.ExecRecord {
	t.Helper()
	list, err := n.ExecHistory(id)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func mustOutput(t *testing.T, n *Node, id, exec string) *proto.ExecOutput {
	t.Helper()
	out, err := n.ExecOutput(id, exec)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newHistoryNode(t *testing.T, cfg Config) (*Node, *hookRuntime) {
	n, rt := newHookNode(t, cfg)
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	return n, rt
}

func TestExecHistory(t *testing.T) {
	n, _ := newHistoryNode(t, Config{})
	const sse = "text/event-stream"
	three, zero, failed := 3, 0, -1
	for _, tc := range []struct {
		name   string
		req    proto.ExecRequest
		accept string
		want   proto.ExecOutput
	}{
		{"JSON", proto.ExecRequest{Shell: `printf 'a"é\n'; echo b >&2; exit 3`, Cwd: "/", Stdin: "hush", Env: map[string]string{"K": "hush"}}, "",
			proto.ExecOutput{Stdout: "a\"é\n", Stderr: "b\n", ExecRecord: proto.ExecRecord{Cwd: "/", State: "exited", ExitCode: &three}}},
		{"SSE", proto.ExecRequest{Shell: `printf 'a"é\n'; echo b >&2; exit 3`}, sse,
			proto.ExecOutput{Stdout: "a\"é\n", Stderr: "b\n", ExecRecord: proto.ExecRecord{State: "exited", ExitCode: &three}}},
		{"argv", proto.ExecRequest{Cmd: []string{"echo", "x y"}}, "",
			proto.ExecOutput{Stdout: "x y\n", ExecRecord: proto.ExecRecord{State: "exited", ExitCode: &zero}}},
		{"argv SSE", proto.ExecRequest{Cmd: []string{"echo", "x y"}}, sse,
			proto.ExecOutput{Stdout: "x y\n", ExecRecord: proto.ExecRecord{State: "exited", ExitCode: &zero}}},
		{"timeout", proto.ExecRequest{Shell: "echo a; exec sleep 50", TimeoutMs: 300}, "",
			proto.ExecOutput{Stdout: "a\n", ExecRecord: proto.ExecRecord{State: "exited", ExitCode: &failed, TimedOut: true, Error: "timed out"}}},
		{"timeout SSE", proto.ExecRequest{Shell: "echo a; exec sleep 50", TimeoutMs: 300}, sse,
			proto.ExecOutput{Stdout: "a\n", ExecRecord: proto.ExecRecord{State: "exited", ExitCode: &failed, TimedOut: true, Error: "timed out"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now()
			w := guestExec(t, n, "sb1", tc.req, tc.accept)
			rec := mustHistory(t, n, "sb1")[0]
			if id := w.Header().Get(proto.HeaderExecID); id != rec.ID || !proto.ValidExecID(id) {
				t.Errorf("the answer says %q, the history %q", id, rec.ID)
			}
			got := *mustOutput(t, n, "sb1", rec.ID)
			if got.StartedAt.Before(before.Add(-time.Second)) || got.StartedAt.After(time.Now()) || got.DurationMs < int64(tc.req.TimeoutMs) || got.DurationMs > 20_000 {
				t.Errorf("started %s, took %d ms", got.StartedAt, got.DurationMs)
			}
			want := tc.want
			want.ID, want.Cmd, want.Shell = rec.ID, tc.req.Cmd, tc.req.Shell
			want.StartedAt, want.DurationMs = got.StartedAt, got.DurationMs
			g, _ := json.Marshal(got)
			if w, _ := json.Marshal(want); !bytes.Equal(g, w) {
				t.Errorf("got  %s\nwant %s", g, w)
			}
			if bytes.Contains(g, []byte("hush")) {
				t.Error("the history has the environment or the stdin")
			}
		})
	}

	// What the guest refuses didn't run, and other calls aren't commands.
	count := len(mustHistory(t, n, "sb1"))
	for _, body := range []string{`{}`, `{`, `{"shell":"true","cwd":7}`, `{"shell":"` + strings.Repeat("x", 1<<20) + `"}`, `{"shell":"true","user":"no such"}`} {
		if w := guestExecBody(t, n, "sb1", []byte(body), ""); w.Code == http.StatusOK {
			t.Errorf("%.30s: %d", body, w.Code)
		}
	}
	if got := mustHistory(t, n, "sb1"); len(got) != count {
		t.Errorf("%d commands, want %d: %+v", len(got), count, got[0])
	}

	w := guestExec(t, n, "sb1", proto.ExecRequest{Shell: "sleep 50", Background: true}, "")
	var res proto.ExecResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.PID == 0 {
		t.Fatalf("%s, %v", w.Body, err)
	}
	if rec := mustHistory(t, n, "sb1")[0]; rec.State != proto.ExecBackground || rec.PID != res.PID || rec.ExitCode != nil {
		t.Errorf("in the background: %+v", rec)
	}
	if _, err := n.ExecOutput("sb1", "ex_0"); !errors.Is(err, errNoExec) {
		t.Errorf("unknown exec: %v", err)
	}
	if _, err := n.ExecHistory("sb2"); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("unknown sandbox: %v", err)
	}
}

// While a command runs, its output so far is there; when its caller goes away,
// nobody knows how it ended.
// A command that outlives wait_ms is recorded as the background process it
// became, with its PID and what it had printed.
func TestExecHistoryAfterWaitMs(t *testing.T) {
	n, _ := newHistoryNode(t, Config{})
	w := guestExec(t, n, "sb1", proto.ExecRequest{Shell: "echo so far; exec sleep 30", WaitMs: 200}, "")
	var res proto.ExecResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || !res.Running || res.PID == 0 {
		t.Fatalf("%s, %v", w.Body, err)
	}
	guestExec(t, n, "sb1", proto.ExecRequest{Shell: "echo done", WaitMs: 20_000}, "")
	list := mustHistory(t, n, "sb1")
	if len(list) != 2 {
		t.Fatalf("%+v", list)
	}
	for _, rec := range list {
		out := mustOutput(t, n, "sb1", rec.ID)
		if rec.Shell == "echo done" {
			if rec.State != proto.ExecExited || rec.Background || rec.PID != 0 || out.Stdout != "done\n" {
				t.Errorf("the short one: %+v", out)
			}
			continue
		}
		if rec.State != proto.ExecBackground || !rec.Background || rec.PID != res.PID || rec.ExitCode != nil || out.Stdout != "so far\n" {
			t.Errorf("the long one: %+v", out)
		}
	}
}

func TestExecHistoryOfARunningCommand(t *testing.T) {
	n, _ := newHistoryNode(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequestWithContext(ctx, "POST", "/internal/v1/sandboxes/sb1/guest/v1/exec", strings.NewReader(`{"shell":"echo first; exec sleep 50"}`))
		r.Header.Set(proto.HeaderNodeToken, "tok")
		r.Header.Set("Accept", "text/event-stream")
		defer func() { _ = recover() }() // http.ErrAbortHandler
		n.Handler().ServeHTTP(httptest.NewRecorder(), r)
	}()
	var out *proto.ExecOutput
	waitFor(t, "the output so far", func() bool {
		list := mustHistory(t, n, "sb1")
		if len(list) == 0 {
			return false
		}
		out = mustOutput(t, n, "sb1", list[0].ID)
		return out.Stdout != ""
	})
	if out.State != proto.ExecRunning || out.ExitCode != nil || out.Stdout != "first\n" {
		t.Errorf("while it runs: %+v", out)
	}
	cancel()
	<-done
	if out = mustOutput(t, n, "sb1", out.ID); out.State != proto.ExecInterrupted || out.ExitCode != nil || out.Stdout != "first\n" {
		t.Errorf("after its caller left: %+v", out)
	}
}

// Whatever the sandbox does, asking for its history leaves it like that.
func TestExecHistoryWakesNothing(t *testing.T) {
	n, rt := newHistoryNode(t, Config{HibernateAfter: time.Nanosecond, StateDir: t.TempDir()})
	guestExec(t, n, "sb1", proto.ExecRequest{Shell: "echo kept"}, "")
	id := mustHistory(t, n, "sb1")[0].ID
	resumed := false
	rt.onResume = func(context.Context, string) error { resumed = true; return nil }
	check := func(state string) {
		t.Helper()
		e, _ := n.get("sb1")
		e.op.Lock() // it doesn't wait for what happens to the sandbox either
		last := e.lastActive.Load()
		if got := mustHistory(t, n, "sb1"); len(got) != 1 || got[0].ID != id {
			t.Errorf("%s: %+v", state, got)
		}
		if out := mustOutput(t, n, "sb1", id); out.Stdout != "kept\n" {
			t.Errorf("%s: %+v", state, out)
		}
		if e.lastActive.Load() != last || resumed {
			t.Errorf("%s: asking for the history was activity", state)
		}
		e.op.Unlock()
		wantState(t, n, "sb1", state)
	}
	check(proto.StateRunning)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	check(proto.StatePaused)
	n.reap(t.Context())
	check(proto.StateHibernated)
	if e, _ := n.get("sb1"); e.history.runs != nil {
		t.Error("the history of a hibernated sandbox is still in memory")
	}

	// It goes on after a resume.
	rt.onResume = nil
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	guestExec(t, n, "sb1", proto.ExecRequest{Shell: "echo more"}, "")
	if got := mustHistory(t, n, "sb1"); len(got) != 2 || got[1].ID != id || got[0].Shell != "echo more" {
		t.Errorf("after a resume: %+v", got)
	}
}

func TestExecHistoryOnDisk(t *testing.T) {
	disk := newHostDisk(t)
	cfg := Config{HibernateAfter: time.Nanosecond}
	n, _, _ := disk.start(t, cfg)
	n.SetToken("tok")
	for _, id := range []string{"sb1", "sb2"} {
		mustCreate(t, n, id)
		guestExec(t, n, id, proto.ExecRequest{Shell: "echo very-private"}, "")
		hibernate(t, n, id)
	}
	file := func(id string) string { return filepath.Join(disk.state, "history", id+".rec") }
	b, err := os.ReadFile(file("sb1"))
	if err != nil || bytes.Contains(b, []byte("private")) {
		t.Fatalf("not encrypted, or not there: %v", err)
	}
	if fi, err := os.Stat(file("sb1")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi.Mode(), err)
	}
	n.Close()

	// Of a sandbox that is gone, half-written, and moved to another's name.
	if err := os.WriteFile(file("gone"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disk.state, "history", recordTmp+"1"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file("sb2"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	n, _, _ = disk.start(t, cfg)
	n.SetToken("tok")
	list := mustHistory(t, n, "sb1")
	if len(list) != 1 || list[0].State != proto.ExecExited || mustOutput(t, n, "sb1", list[0].ID).Stdout != "very-private\n" {
		t.Errorf("after a restart: %+v", list)
	}
	wantState(t, n, "sb1", proto.StateHibernated)
	if got, err := n.ExecHistory("sb2"); err == nil {
		t.Errorf("the history of another sandbox passed: %+v", got)
	}
	// The sandbox works all the same.
	if _, err := n.Resume(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	if w := guestExec(t, n, "sb2", proto.ExecRequest{Shell: "echo new"}, ""); w.Code != http.StatusOK {
		t.Errorf("exec with a damaged history: %d %s", w.Code, w.Body)
	}
	if list := mustHistory(t, n, "sb2"); len(list) != 1 || list[0].Shell != "echo new" {
		t.Errorf("after a damaged history: %+v", list)
	}
	names := func() (out []string) {
		files, err := os.ReadDir(filepath.Join(disk.state, "history"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			out = append(out, f.Name())
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"sb1.rec", "sb2.rec"}) {
		t.Errorf("files: %v", got)
	}
	for _, id := range []string{"sb1", "sb2"} {
		if err := n.Destroy(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if got := names(); len(got) != 0 {
		t.Errorf("left by destroyed sandboxes: %v", got)
	}
}

func TestExecHistoryIsBounded(t *testing.T) {
	n, _ := newHistoryNode(t, Config{})
	// Escapes, so that the limit falls inside characters and inside escapes.
	for _, accept := range []string{"", "text/event-stream"} {
		guestExec(t, n, "sb1", proto.ExecRequest{Shell: `i=0; while [ $i -lt 5000 ]; do printf 'line %05d é"\n' $i; i=$((i+1)); done; echo end`}, accept)
		out := mustOutput(t, n, "sb1", mustHistory(t, n, "sb1")[0].ID)
		if len(out.Stdout) > maxExecOutput || len(out.Stdout) < maxExecOutput-utf8.UTFMax || !out.Truncated || !utf8.ValidString(out.Stdout) ||
			!strings.HasSuffix(out.Stdout, "line 04999 é\"\nend\n") || strings.Contains(out.Stdout, "\ufffd") {
			t.Errorf("accept %q: %d bytes, truncated %v, ends with %q", accept, len(out.Stdout), out.Truncated, out.Stdout[max(0, len(out.Stdout)-40):])
		}
	}
	long := strings.Repeat("é", maxExecCmd)
	guestExec(t, n, "sb1", proto.ExecRequest{Shell: "true x" + long}, "")
	guestExec(t, n, "sb1", proto.ExecRequest{Cmd: append([]string{"true"}, slices.Repeat([]string{long[:100]}, 100)...)}, "")
	for _, rec := range mustHistory(t, n, "sb1")[:2] {
		cmd := rec.Shell + strings.Join(rec.Cmd, "")
		if len(cmd) > maxExecCmd || len(cmd) < maxExecCmd-utf8.UTFMax || !rec.CmdTruncated || !utf8.ValidString(cmd) {
			t.Errorf("%d bytes of the command, truncated %v", len(cmd), rec.CmdTruncated)
		}
	}

	// Straight to the recorder: a hundred commands with much output each.
	e, _ := n.get("sb1")
	big := []byte(`{"exit_code":0,"stdout":"` + strings.Repeat("a", 2*maxExecOutput) + `","stderr":"` + strings.Repeat("b", maxExecOutput) + `"}`)
	for i := range 3 * maxExecRuns {
		r := n.recordExec(e, fmt.Appendf(nil, `{"shell":"n %d"}`, i), nil)
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(big))}
		r.answer(resp)
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
	}
	list := mustHistory(t, n, "sb1")
	if len(list) != maxExecRuns || list[0].Shell != fmt.Sprint("n ", 3*maxExecRuns-1) {
		t.Fatalf("%d commands, the newest %+v", len(list), list[0])
	}
	total, held, with := 0, 0, 0
	for _, r := range e.history.runs {
		total += r.stdout.size() + r.stderr.size()
		held += cap(r.stdout.buf) + cap(r.stderr.buf)
		if r.stdout.size() > 0 {
			with++
		}
	}
	if total > maxExecOutAll || held > maxExecOutAll*5/4 || with != maxExecOutAll/(2*maxExecOutput) {
		t.Errorf("%d bytes of output (%d held), of %d commands", total, held, with)
	}
	if out := mustOutput(t, n, "sb1", list[len(list)-1].ID); !out.Truncated || out.Stdout != "" || *out.ExitCode != 0 {
		t.Errorf("the oldest: truncated %v, %d bytes", out.Truncated, len(out.Stdout))
	}
}

// The race detector watches.
func TestExecHistoryConcurrently(t *testing.T) {
	n, _ := newHistoryNode(t, Config{HibernateAfter: time.Nanosecond, StateDir: t.TempDir()})
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for range 3 {
		goIn(&readers, func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				list, err := n.ExecHistory("sb1")
				if err != nil {
					t.Error(err)
					return
				}
				for _, r := range list {
					if _, err := n.ExecOutput("sb1", r.ID); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	const each = 8
	for i := range 4 {
		goIn(&writers, func() {
			for j := range each {
				shell := fmt.Sprintf("echo %d-%d", i, j)
				w := guestExec(t, n, "sb1", proto.ExecRequest{Shell: shell}, []string{"", "text/event-stream"}[j%2])
				if out, err := n.ExecOutput("sb1", w.Header().Get(proto.HeaderExecID)); err != nil || "echo "+out.Stdout != shell+"\n" {
					t.Errorf("%s: %+v, %v", shell, out, err)
				}
			}
		})
	}
	goIn(&writers, func() { // the reaper, in between: it moves the history to disk and back
		for range 10 {
			e, _ := n.get("sb1")
			e.op.Lock()
			n.saveHistory(e)
			e.op.Unlock()
			time.Sleep(5 * time.Millisecond)
		}
	})
	writers.Wait()
	close(stop)
	readers.Wait()
	if got := mustHistory(t, n, "sb1"); len(got) != 4*each {
		t.Errorf("%d commands, want %d", len(got), 4*each)
	}
}

func TestForkHasNoHistory(t *testing.T) {
	n, _ := newHistoryNode(t, Config{})
	guestExec(t, n, "sb1", proto.ExecRequest{Shell: "true"}, "")
	if _, err := n.Fork(t.Context(), "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	if got := mustHistory(t, n, "sb2"); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

// scanAll gives an answer to a recorder in pieces of size bytes.
func scanAll(answer []byte, sse bool, size int) (*execRun, bool) {
	run := &execRun{stdout: tail{max: maxExecOutput}, stderr: tail{max: maxExecOutput}}
	r := &recorder{h: &execHistory{}, run: run}
	scan := r.scanResult()
	if sse {
		scan = r.scanEvents()
	}
	for p := range slices.Chunk(answer, size) {
		scan(p)
	}
	return run, r.ended
}

// What the recorder reads in an answer is what encoding/json reads, however the
// answer is cut; and no answer, however wrong, makes it hold much or panic.
func FuzzExecAnswer(f *testing.F) {
	f.Add([]byte(`{"exit_code":3,"stdout":"a\n\"\\é\ud83d\ude00","stderr":"\u00e9\ud83d","duration_ms":5,"oom_killed":true,"oom_kills":2}`), uint8(1))
	f.Add([]byte("\n\n{\"x\":{\"stdout\":\"no\",\"y\":[1,\"]}\"]},\"stdout\":\"yes\",\"exit_code\" : -1 }\n"), uint8(3))
	f.Add([]byte(`{"stdout":"\ud83dx","error":"\udc00","timed_out":true,"pid":7}`), uint8(2))
	f.Add([]byte("event: stdout\ndata: {\"type\":\"stdout\",\"data\":\"a\"}\n\n: ping\n\ndata: {\"type\":\"exit\",\"exit_code\":4}\n\n"), uint8(5))
	f.Fuzz(func(t *testing.T, b []byte, size uint8) {
		n := int(size)%64 + 1
		for _, sse := range []bool{false, true} {
			run, _ := scanAll(b, sse, n)
			for _, tl := range []tail{run.stdout, run.stderr} {
				if tl.size() > maxExecOutput || !utf8.ValidString(tl.String()) {
					t.Fatalf("%d bytes, %q", tl.size(), tl.String())
				}
			}
			if whole, _ := scanAll(b, sse, max(1, len(b))); whole.stdout.String() != run.stdout.String() || whole.stderr.String() != run.stderr.String() {
				t.Fatalf("in pieces of %d: %q and %q, whole: %q and %q", n, run.stdout.String(), run.stderr.String(), whole.stdout.String(), whole.stderr.String())
			}
		}
		// The other way around: any output that a guest can answer with.
		text := strings.ToValidUTF8(string(b), "?")
		res := proto.ExecResult{ExitCode: len(b), Stdout: text, Stderr: text + "!", DurationMs: 9, Truncated: len(b)%2 == 0, OOMKilled: len(b)%3 == 0, OOMKills: len(b) % 5}
		enc, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		run, ended := scanAll(enc, false, n)
		if got := run.output(); !ended || got.Stdout != res.Stdout || got.Stderr != res.Stderr || *got.ExitCode != res.ExitCode ||
			got.Truncated != res.Truncated || got.OOMKilled != res.OOMKilled || got.OOMKills != res.OOMKills || got.DurationMs != 9 {
			t.Fatalf("%s\nread as %+v", enc, got)
		}
		var stream []byte
		for _, ev := range []proto.ExecEvent{{Type: "stdout", Data: text}, {Type: "stderr", Data: "x"}, {Type: "stdout", Data: text}, {Type: "error", Data: "timed out"}, {Type: "exit", ExitCode: len(b), OOMKilled: res.OOMKilled, OOMKills: res.OOMKills}} {
			enc, _ := json.Marshal(ev)
			stream = fmt.Appendf(stream, "event: %s\ndata: %s\n\n: ping\n\n", ev.Type, enc)
		}
		run, ended = scanAll(stream, true, n)
		if got := run.output(); !ended || got.Stdout != text+text || got.Stderr != "x" || !got.TimedOut || len(b) > 0 && *got.ExitCode != len(b) || got.OOMKilled != res.OOMKilled || got.OOMKills != res.OOMKills {
			t.Fatalf("%s\nread as %+v", stream, got)
		}
	})
}

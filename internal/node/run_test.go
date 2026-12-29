package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const runStdin = "stdin-secret-5f1c"

func createRun(t *testing.T, n *Node, id string, run proto.RunRequest) *proto.NodeSandbox {
	t.Helper()
	s, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, Run: &run})
	if err != nil {
		t.Fatal(err)
	}
	if s.Run == nil || s.Run.State != proto.RunRunning || s.Run.PID == 0 || s.Run.StartedAt.IsZero() {
		t.Fatalf("%+v", s.Run)
	}
	return s
}

// ranOut reaps until the command of a sandbox isn't running any more.
func ranOut(t *testing.T, n *Node, id string) *proto.NodeSandbox {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		n.reap(context.Background())
		if s, err := n.Get(id); err != nil {
			t.Fatal(err)
		} else if s.Run.State != proto.RunRunning {
			return s
		}
	}
	t.Fatal("the command did not end")
	return nil
}

// toldRun is what the node tells the gateway about the end of the command.
func toldRun(t *testing.T, n *Node, id string) *proto.SandboxRun {
	t.Helper()
	evs, _ := n.events.next()
	var run *proto.SandboxRun
	for _, ev := range evs {
		if ev.SandboxID == id && ev.Type == proto.EventSandboxExited {
			if run != nil {
				t.Fatal("the end was told twice")
			}
			run = ev.Run
		}
	}
	return run
}

func TestRunEnds(t *testing.T) {
	stay := (*proto.RunOnExit)(nil)
	for _, x := range []struct {
		name   string
		run    proto.RunRequest
		code   int
		late   bool
		paused bool
	}{
		{"well", proto.RunRequest{Shell: "read x; test $x = " + runStdin, Stdin: runStdin + "\n", OnExit: &proto.RunOnExit{DeleteAfterSec: 60}}, 0, false, true},
		{"badly", proto.RunRequest{Cmd: []string{"/bin/sh", "-c", "exit $CODE"}, Env: map[string]string{"CODE": "7"}, OnExit: &proto.RunOnExit{}}, 7, false, true},
		{"and stays", proto.RunRequest{Shell: "exit 1", OnExit: stay}, 1, false, false},
		{"too late", proto.RunRequest{Shell: "sleep 60", TimeoutMs: 50, OnExit: &proto.RunOnExit{}}, -1, true, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			n, _ := newHookNode(t, Config{StateDir: t.TempDir()})
			createRun(t, n, "sb1", x.run)
			s := ranOut(t, n, "sb1")
			r := s.Run
			if r.State != proto.RunExited || r.ExitCode == nil || *r.ExitCode != x.code || r.TimedOut != x.late || r.Error != "" {
				t.Errorf("%+v", r)
			}
			if r.ExitedAt == nil || r.ExitedAt.Before(r.StartedAt) || r.ExitedAt.After(time.Now()) {
				t.Errorf("from %v to %v", r.StartedAt, r.ExitedAt)
			}
			state, reason := proto.StateRunning, ""
			if x.paused {
				state, reason = proto.StatePaused, proto.PausedByExit
			}
			if s.State != state || s.PauseReason != reason {
				t.Errorf("it is %s (%s), want %s (%s)", s.State, s.PauseReason, state, reason)
			}
			if told := toldRun(t, n, "sb1"); told == nil || told.State != r.State || *told.ExitCode != x.code || !told.ExitedAt.Equal(*r.ExitedAt) {
				t.Errorf("told %+v", told)
			}
		})
	}
}

// What the command reads is nowhere that outlives its start.
func TestRunStdinIsNowhere(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	createRun(t, n.Node, "sb1", proto.RunRequest{Shell: "cat > /dev/null; sleep 60", Stdin: runStdin, Env: map[string]string{"TOKEN": "env-secret-77d0"}})
	hist := mustHistory(t, n.Node, "sb1")
	if len(hist) != 1 || !strings.HasPrefix(hist[0].Shell, "cat") || !hist[0].Background || hist[0].PID == 0 || hist[0].State != proto.ExecBackground {
		t.Errorf("history: %+v", hist)
	}
	s, _ := n.Get("sb1")
	evs, _ := n.events.next()
	b, _ := json.Marshal([]any{hist, s, evs, n.List()})
	found := func(where string, b []byte) {
		for _, secret := range []string{runStdin, "env-secret-77d0"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s has %q", where, secret)
			}
		}
	}
	found("the API", b)
	found("the log", n.log.Bytes())
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	files := 0
	filepath.WalkDir(d.state, func(p string, de fs.DirEntry, err error) error {
		if b, _ := os.ReadFile(p); err == nil && !de.IsDir() {
			files++
			found(p, b)
		}
		return nil
	})
	if files == 0 {
		t.Error("no files to look at")
	}
}

func TestRunThatCantStart(t *testing.T) {
	n, rt := newHookNode(t, Config{StateDir: t.TempDir()})
	for name, run := range map[string]proto.RunRequest{
		"no such program":   {Cmd: []string{"/no/such/program"}},
		"no such user":      {Shell: "true", User: "nobody-here"},
		"no such directory": {Shell: "true", Cwd: "/no/such/dir"},
	} {
		t.Run(name, func(t *testing.T) {
			run.Stdin = runStdin
			body, _ := json.Marshal(proto.NodeCreateRequest{ID: "sb1", Run: &run})
			w := httptest.NewRecorder()
			n.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/internal/v1/sandboxes", bytes.NewReader(body)))
			e, ok := proto.ParseError(w.Body.Bytes())
			if w.Code != http.StatusUnprocessableEntity || !ok || e.Code != proto.CodeRunFailed || !strings.HasPrefix(e.Message, "run: ") || strings.Contains(e.Message, runStdin) {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			if len(n.List()) != 0 || rt.isLive("sb1") {
				t.Error("the sandbox is there")
			}
		})
	}
	if files, _ := filepath.Glob(filepath.Join(n.cfg.StateDir, "runs", "*")); len(files) != 0 {
		t.Errorf("left: %v", files)
	}
}

// Who waits for the create may go away at any moment: then there is no sandbox.
func TestRunOfACallerThatLeft(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	rt.onDial = func(string) { cancel() }
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Run: &proto.RunRequest{Shell: "sleep 60"}}); err == nil {
		t.Fatal("it was created")
	}
	if len(n.List()) != 0 || rt.isLive("sb1") {
		t.Error("the sandbox is there")
	}
}

// The next process of the node knows the command, and how it ended while there
// was none.
func TestRunOutlivesTheNode(t *testing.T) {
	for _, how := range []string{"Close", "kill -9"} {
		t.Run(how, func(t *testing.T) {
			d, m := newHostDisk(t), newKeptMachine(t)
			first := startKept(t, d, m)
			gate := filepath.Join(t.TempDir(), "gate")
			wait := "while ! test -e " + gate + "; do sleep 0.01; done; exit 5"
			for _, id := range []string{"sb1", "sb2"} {
				createRun(t, first.Node, id, proto.RunRequest{Shell: wait, OnExit: &proto.RunOnExit{DeleteAfterSec: 60}})
			}
			if err := first.Destroy(t.Context(), "sb2"); err != nil {
				t.Fatal(err)
			}
			next := d
			if how == "Close" {
				if err := first.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				next = first.kill(t)
			}
			second := startKept(t, next, m)
			second.reap(context.Background())
			if s, err := second.Get("sb1"); err != nil || s.State != proto.StateRunning || s.Run == nil || s.Run.State != proto.RunRunning {
				t.Fatalf("%+v %v; log: %s", s, err, second.log)
			}
			if err := second.Close(); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(gate, nil, 0o600)
			time.Sleep(100 * time.Millisecond) // it ends without a node
			opened := time.Now()
			third := startKept(t, next, m)
			s := ranOut(t, third.Node, "sb1")
			if s.Run.State != proto.RunExited || *s.Run.ExitCode != 5 || s.Run.OnExit == nil || !s.Run.ExitedAt.Before(opened) {
				t.Errorf("%+v, the node is back since %v", s.Run, opened)
			}
			if r := toldRun(t, third.Node, "sb1"); r == nil || r.State != proto.RunExited {
				t.Errorf("told %+v", r)
			}
			if files, _ := filepath.Glob(filepath.Join(next.state, "runs", "*")); len(files) != 1 {
				t.Errorf("%v", files)
			}
			if err := third.Destroy(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if files, _ := filepath.Glob(filepath.Join(next.state, "runs", "*")); len(files) != 0 {
				t.Errorf("left: %v", files)
			}
		})
	}
}

// The end that was seen is not told again by the next process.
func TestRunEndsOnce(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	createRun(t, first.Node, "sb1", proto.RunRequest{Shell: "exit 3"})
	ranOut(t, first.Node, "sb1")
	evs, _ := first.events.next()
	first.events.sent(evs[len(evs)-1].ID)
	second := startKept(t, first.kill(t), m)
	second.reap(context.Background())
	if s, err := second.Get("sb1"); err != nil || s.Run.State != proto.RunExited || *s.Run.ExitCode != 3 {
		t.Fatalf("%+v %v", s, err)
	}
	if r := toldRun(t, second.Node, "sb1"); r != nil {
		t.Errorf("told %+v", r)
	}
}

// After the machine started again there may be another process with the number.
func TestRunInterruptedByAnotherStart(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	createRun(t, n, "sb1", proto.RunRequest{Shell: "sleep 60", OnExit: &proto.RunOnExit{DeleteAfterSec: 60}})
	e, _ := n.get("sb1")
	e.op.Lock()
	if err := rt.bindRuntime.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.bindRuntime.Create(t.Context(), e.spec); err != nil {
		t.Fatal(err)
	}
	e.guestRT.CloseIdleConnections()
	e.op.Unlock()
	s := ranOut(t, n, "sb1")
	if s.Run.State != proto.RunInterrupted || s.Run.ExitCode != nil || s.Run.ExitedAt == nil || s.Run.Error == "" || s.PauseReason != proto.PausedByExit {
		t.Errorf("%+v %s", s.Run, s.PauseReason)
	}
	if r := toldRun(t, n, "sb1"); r == nil || r.State != proto.RunInterrupted {
		t.Errorf("told %+v", r)
	}
}

func TestSandboxStaysAwakeForItsRun(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Millisecond})
	gate := filepath.Join(t.TempDir(), "gate")
	createRun(t, n, "sb1", proto.RunRequest{Shell: "while ! test -e " + gate + "; do sleep 0.01; done", OnExit: &proto.RunOnExit{DeleteAfterSec: 60}})
	e, _ := n.get("sb1")
	e.lastActive.Store(time.Now().Add(-time.Hour).UnixNano())
	for range 3 {
		n.reap(context.Background())
	}
	wantState(t, n, "sb1", proto.StateRunning)

	// It isn't taken away from who uses it.
	e.open.Add(1)
	os.WriteFile(gate, nil, 0o600)
	ranOut(t, n, "sb1")
	n.reap(context.Background())
	wantState(t, n, "sb1", proto.StateRunning)
	e.open.Add(-1)
	n.reap(context.Background())
	wantState(t, n, "sb1", proto.StatePaused)

	// Whoever wakes it can use it.
	if r := guestExec(t, n, "sb1", proto.ExecRequest{Shell: "echo hi"}, ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "hi") {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
	e.busyAt.Store(0)
	e.touch()
	n.cfg.IdleTimeout = time.Hour
	n.reap(context.Background())
	wantState(t, n, "sb1", proto.StateRunning)
}

// A client's pause stops the command, and it goes on afterwards.
func TestRunGoesOnAfterAPause(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	gate := filepath.Join(t.TempDir(), "gate")
	createRun(t, n, "sb1", proto.RunRequest{Shell: "while ! test -e " + gate + "; do sleep 0.01; done; exit 2", OnExit: &proto.RunOnExit{}})
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	n.reap(context.Background())
	if s, _ := n.Get("sb1"); s.State != proto.StatePaused || s.PauseReason != proto.PausedByUser || s.Run.State != proto.RunRunning {
		t.Fatalf("%+v %+v", s, s.Run)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(gate, nil, 0o600)
	if s := ranOut(t, n, "sb1"); *s.Run.ExitCode != 2 || s.PauseReason != proto.PausedByExit {
		t.Errorf("%+v %+v", s, s.Run)
	}
}

// Another copy would run the command, with what it read, a second time.
func TestNoCopiesWhileItRuns(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	gate := filepath.Join(t.TempDir(), "gate")
	createRun(t, n, "sb1", proto.RunRequest{Shell: "while ! test -e " + gate + "; do sleep 0.01; done"})
	fork := func() (int, string) {
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/internal/v1/sandboxes/sb1/fork", strings.NewReader(`{"new_id":"sb2"}`)))
		return w.Code, w.Body.String()
	}
	if code, body := fork(); code != http.StatusConflict {
		t.Fatalf("%d %s", code, body)
	}
	if _, err := n.SnapshotForFork(t.Context(), "sb1", "sb2"); err != errStillRuns {
		t.Fatal(err)
	}
	e, _ := n.get("sb1")
	os.WriteFile(gate, nil, 0o600)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if p, err := e.process(t.Context(), e.run.shown.Load().PID); err == nil && !p.Running {
			break
		}
	}
	// It looks again: the reaper has not been there.
	if code, body := fork(); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if s, err := n.Get("sb2"); err != nil || s.Run != nil {
		t.Errorf("%+v %v", s, err)
	}
}

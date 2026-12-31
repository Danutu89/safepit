package node

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

var freePlan = proto.NodeGuard{IdlePause: &proto.IdlePause{MinSec: 1800, MaxSec: 1800}, MaxRun: &proto.MaxRun{StartSec: 7200, MostSec: 28800}}

func mustGuard(t *testing.T, n *Node, id string, g proto.NodeGuard) *proto.NodeSandbox {
	t.Helper()
	s, err := n.SetGuard(t.Context(), id, g)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// later makes everything that a sandbox knows of the time be d ago.
func later(t *testing.T, n *Node, id string, d time.Duration) {
	t.Helper()
	e, ok := n.get(id)
	if !ok {
		t.Fatalf("no sandbox %s", id)
	}
	e.op.Lock()
	defer e.op.Unlock()
	e.lastActive.Add(-int64(d))
	e.clock.began.Add(-int64(d))
	if e.clock.lastCalled.Load() != 0 {
		e.clock.lastCalled.Add(-int64(d))
	}
}

func endsIn(t *testing.T, n *Node, id string, want time.Duration) {
	t.Helper()
	s, err := n.Get(id)
	if err != nil || s.RunEndsAt == nil {
		t.Fatalf("%s has no end: %+v (%v)", id, s, err)
	}
	if left := time.Until(*s.RunEndsAt); left > want || left < want-time.Minute {
		t.Fatalf("%s ends in %s, want %s", id, left, want)
	}
}

func ask(t *testing.T, n *Node, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, httptest.NewRequest(method, "http://node/internal/v1/sandboxes/"+path, strings.NewReader(body)))
	return w
}

// Two hours from the start or the last call, eight at most: whatever holds the
// sandbox awake, and through a restart of the node.
func TestMaxRun(t *testing.T) {
	ctx := t.Context()
	n, _ := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	later(t, n, "sb1", 100*time.Hour)
	mustGuard(t, n, "sb1", freePlan) // counts from now
	endsIn(t, n, "sb1", 2*time.Hour)
	if w := ask(t, n, "POST", "sb1/guest/v1/exec", `{"shell":"sleep 600","background":true}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}

	later(t, n, "sb1", time.Hour)
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StateRunning)
	endsIn(t, n, "sb1", time.Hour)
	// These don't count.
	mustLease(t, n, "sb1", "a")
	ask(t, n, "GET", "sb1/preview/9/", "")
	if _, err := n.WakeAhead(ctx, "sb1", true); err != nil {
		t.Fatal(err)
	}
	mustGuard(t, n, "sb1", freePlan) // no news
	endsIn(t, n, "sb1", time.Hour)
	// These do.
	for _, call := range [][3]string{{"POST", "exec", `{"shell":"true"}`}, {"GET", "procs", ""}, {"GET", "files/list?path=/", ""}} {
		later(t, n, "sb1", time.Minute)
		ask(t, n, call[0], "sb1/guest/v1/"+call[1], call[2])
		endsIn(t, n, "sb1", 2*time.Hour)
	}
	for range 4 { // called every 100 minutes, 7:43 after the start
		later(t, n, "sb1", 100*time.Minute)
		n.reap(ctx)
		wantState(t, n, "sb1", proto.StateRunning)
		ask(t, n, "GET", "sb1/guest/v1/procs", "")
	}
	endsIn(t, n, "sb1", 17*time.Minute)
	later(t, n, "sb1", 17*time.Minute)
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StatePaused)
	if s, _ := n.Get("sb1"); s.PauseReason != proto.PausedByMaxRun || s.RunEndsAt != nil {
		t.Errorf("%+v", s)
	}
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StatePaused)

	// The next call begins another run, with what still ran.
	if w := ask(t, n, "GET", "sb1/guest/v1/procs", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"running":true`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	endsIn(t, n, "sb1", 2*time.Hour)

	// Without the limit it goes on, and a new one counts from when it comes.
	mustGuard(t, n, "sb1", proto.NodeGuard{})
	later(t, n, "sb1", 100*time.Hour)
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StateRunning)
	if s, _ := n.Get("sb1"); s.RunEndsAt != nil {
		t.Errorf("%+v", s)
	}
}

func TestMaxRunOverARestart(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	for _, id := range []string{"sb1", "sb2"} {
		mustCreate(t, n.Node, id)
		mustGuard(t, n.Node, id, freePlan)
		later(t, n.Node, id, 90*time.Minute)
	}
	ask(t, n.Node, "GET", "sb2/guest/v1/procs", "")
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = startKept(t, d, m)
	endsIn(t, n.Node, "sb1", 30*time.Minute)
	endsIn(t, n.Node, "sb2", 2*time.Hour)
	if s, _ := n.Get("sb1"); s.IdlePauseSec == nil || *s.IdlePauseSec != 1800 {
		t.Errorf("%+v", s)
	}
	later(t, n.Node, "sb1", 30*time.Minute)
	n.reap(t.Context())
	wantState(t, n.Node, "sb1", proto.StatePaused)
	wantState(t, n.Node, "sb2", proto.StateRunning)
}

// The command that a sandbox was made for is stopped: nobody would call it to go
// on.
func TestMaxRunOfACommand(t *testing.T) {
	for _, onExit := range []*proto.RunOnExit{nil, {DeleteAfterSec: 60}} {
		n, _ := newHookNode(t, Config{StateDir: t.TempDir()})
		pid := createRun(t, n, "sb1", proto.RunRequest{Shell: "sleep 600", OnExit: onExit}).Run.PID
		mustGuard(t, n, "sb1", freePlan)
		later(t, n, "sb1", 2*time.Hour)
		n.reap(t.Context())
		wantState(t, n, "sb1", proto.StatePaused)
		s, _ := n.Get("sb1")
		if r := s.Run; r.State != proto.RunInterrupted || r.Reason != proto.RunMaxRun || r.Error == "" || r.ExitedAt == nil || r.ExitCode != nil {
			t.Errorf("%+v", r)
		}
		if s.PauseReason != proto.PausedByMaxRun {
			t.Errorf("%+v", s)
		}
		if told := toldRun(t, n, "sb1"); told == nil || told.Reason != proto.RunMaxRun {
			t.Errorf("told %+v", told)
		}
		e, err := n.acquire(t.Context(), "sb1")
		if err != nil {
			t.Fatal(err)
		}
		if p, err := e.process(t.Context(), pid); err != nil || p != nil && p.Running {
			t.Errorf("the command: %+v (%v)", p, err)
		}
		n.reap(t.Context()) // who woke it may use it
		wantState(t, n, "sb1", proto.StateRunning)
	}
}

// One whose guest doesn't give its agent sessions is paused all the same, but
// its memory goes to no snapshot.
func TestMaxRunOfASilentGuest(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond, StateDir: t.TempDir()})
	mustCreate(t, n, "sb1")
	mustGuard(t, n, "sb1", freePlan)
	e, _ := n.get("sb1")
	e.op.Lock()
	e.auth, e.authOut = map[string]proto.AuthBundle{"claude": {}}, false
	real := e.guestCli.HTTP
	e.guestCli.HTTP = &http.Client{Transport: failing{}}
	e.op.Unlock()
	later(t, n, "sb1", 2*time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning) // it may answer in a moment
	later(t, n, "sb1", time.Minute)
	for range 3 {
		n.reap(t.Context())
		wantState(t, n, "sb1", proto.StatePaused)
	}
	if s, _ := n.Get("sb1"); s.PauseReason != proto.PausedByMaxRun {
		t.Errorf("%+v", s)
	}
	e.op.Lock()
	e.guestCli.HTTP, e.auth = real, nil
	e.op.Unlock()
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	later(t, n, "sb1", 2*time.Hour)
	n.reap(t.Context())
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
	_ = rt
}

type failing struct{}

func (failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("silent") }

// What an owner may have bounds the time of each sandbox, wherever that is from.
func TestIdlePauseOfAnOwner(t *testing.T) {
	bounds := proto.IdlePause{MinSec: 600, MaxSec: 1800}
	off := proto.IdlePause{MinSec: 600, CanDisable: true}
	for name, c := range map[string]struct {
		node time.Duration
		own  int
		p    *proto.IdlePause
		want time.Duration // 0: never
	}{
		"nothing set":            {time.Hour, 0, nil, time.Hour},
		"off without bounds":     {time.Hour, -1, nil, 0},
		"too long on the node":   {time.Hour, 0, &bounds, 30 * time.Minute},
		"too short on the node":  {time.Minute, 0, &bounds, 10 * time.Minute},
		"never on the node":      {0, 0, &bounds, 30 * time.Minute},
		"within":                 {time.Hour, 900, &bounds, 15 * time.Minute},
		"too long":               {time.Hour, 7200, &bounds, 30 * time.Minute},
		"too short":              {time.Hour, 60, &bounds, 10 * time.Minute},
		"off":                    {time.Hour, -1, &bounds, 30 * time.Minute},
		"off as it may be":       {time.Hour, -1, &off, 0},
		"no most":                {time.Hour, 0, &off, time.Hour},
		"too short with no most": {time.Hour, 1, &off, 10 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			n, _ := newHookNode(t, Config{IdleTimeout: c.node})
			createIdle(t, n, "sb1", proto.IdleLimits{IdlePauseSec: 77})
			s := mustGuard(t, n, "sb1", proto.NodeGuard{IdlePauseSec: &c.own, IdlePause: c.p})
			e, _ := n.get("sb1")
			if got := n.pauseAfter(e); got != c.want {
				t.Errorf("paused after %s, want %s", got, c.want)
			}
			switch {
			case c.own == 0 && c.p == nil:
				if s.IdlePauseSec != nil {
					t.Errorf("shown: %d", *s.IdlePauseSec)
				}
			case s.IdlePauseSec == nil:
				t.Error("not shown")
			case c.want == 0 && *s.IdlePauseSec != -1, c.want != 0 && *s.IdlePauseSec != int(c.want/time.Second):
				t.Errorf("shown: %d", *s.IdlePauseSec)
			}
		})
	}
}

// Its record has the time of a sandbox, for a node of before too.
func TestIdlePauseIsRecorded(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	mustCreate(t, n.Node, "sb1")
	sec := 60
	mustGuard(t, n.Node, "sb1", proto.NodeGuard{IdlePauseSec: &sec})
	mustGuard(t, n.Node, "sb1", proto.NodeGuard{}) // of a gateway that doesn't know it
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = startKept(t, d, m)
	if e, _ := n.get("sb1"); e.idle.IdlePauseSec != 60 {
		t.Errorf("%+v", e.idle)
	}
}

// chunks gives what is written in reads of one byte up to all of it.
type chunks struct {
	net.Conn
	b    []byte
	size int
}

func (c *chunks) Read(p []byte) (int, error) {
	n := copy(p[:min(len(p), c.size)], c.b)
	c.b = c.b[n:]
	return n, nil
}

// Of what goes to the guest through a terminal or a tunnel, only the answers of
// the gateway don't count.
func TestInputOfATerminalCounts(t *testing.T) {
	for _, size := range []int{1, 3, 5, 7, 1000} {
		var b []byte
		for _, f := range []ptywire.Frame{
			{Type: ptywire.TCPPong}, {Type: ptywire.TCPData, Data: bytes.Repeat([]byte{ptywire.TCPPong}, 40)}, {Type: ptywire.TCPPong}, {Type: ptywire.TCPPong},
			{Type: ptywire.Stdin, Data: []byte("x")}, {Type: ptywire.Resize, Data: make([]byte, 4)}, {Type: ptywire.TCPPong},
		} {
			b = ptywire.Append(b, f)
		}
		saw := 0
		c := &inputConn{Conn: &chunks{b: b, size: size}, called: func() { saw++ }}
		p := make([]byte, 4096)
		for {
			if n, _ := c.Read(p); n == 0 {
				break
			}
		}
		if saw != 3 {
			t.Errorf("in reads of %d: %d calls, want 3", size, saw)
		}
	}
}

// What outlives the check of a request ends with the run; an exec doesn't.
func TestMaxRunCutsConnections(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	mustGuard(t, n, "sb1", freePlan)
	e, _ := n.get("sb1")
	under := func(method, path string, cut bool) context.Context {
		r := httptest.NewRequest(method, "/x", nil)
		r.SetPathValue("path", path)
		if cutWithRun(r) != cut {
			t.Errorf("%s %s: cut is %v", method, path, !cut)
		}
		r, _ = e.whileOpen(r, cut)
		return r.Context()
	}
	var open, cut []context.Context
	open = append(open, under("POST", "v1/exec", false), under("PUT", "v1/files", false))
	cut = append(cut, under("POST", "v1/pty", true), under("POST", "v1/tcp/22", true), under("GET", "v1/procs/7/logs", true), under("POST", "v1/files/archive", true))
	later(t, n, "sb1", 2*time.Hour)
	n.reap(t.Context())
	for _, c := range open {
		if c.Err() != nil {
			t.Error("a call that waits for its answer was cut")
		}
	}
	for i, c := range cut {
		if c.Err() == nil {
			t.Errorf("the connection %d is still open", i)
		}
	}
}

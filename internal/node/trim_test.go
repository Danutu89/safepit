package node

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// trimRuntime is hookRuntime with a disk that gives back what is trimmed.
type trimRuntime struct{ *hookRuntime }

func (trimRuntime) Trims() bool { return true }

// newTrimNode has guests that answer a trim with answer, and counts them.
func newTrimNode(t *testing.T, cfg Config, answer http.HandlerFunc) (*Node, *atomic.Int32) {
	t.Helper()
	n, rt := newHookNode(t, cfg)
	n.cfg.Runtime = trimRuntime{rt}
	agent, err := guest.New(guest.Config{Root: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	trims := new(atomic.Int32)
	rest := agent.ControlHandler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/system/trim" {
			rest.ServeHTTP(w, r)
			return
		}
		trims.Add(1)
		answer(w, r)
	}))
	t.Cleanup(func() { agent.Close(); ts.CloseClientConnections(); ts.Close() })
	rt.dial = func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", ts.Listener.Addr().String())
	}
	return n, trims
}

func trimmed(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, proto.TrimResponse{Supported: true, Done: true, Bytes: 1 << 20})
}

// trimEnded waits for the trim that runs.
func trimEnded(t *testing.T, n *Node, id string) {
	t.Helper()
	e, _ := n.get(id)
	for range 1000 {
		if !e.trim.running.Load() && len(n.trimming) == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the trim did not end")
}

// lastTrim makes the last trim of a sandbox be d ago.
func lastTrim(n *Node, id string, d time.Duration) {
	e, _ := n.get(id)
	e.trim.at.Store(time.Now().Add(-d).UnixNano())
}

func wantTrims(t *testing.T, trims *atomic.Int32, want int32) {
	t.Helper()
	if got := trims.Load(); got != want {
		t.Errorf("%d trims, want %d", got, want)
	}
}

func TestTrimBeforeAnIdlePause(t *testing.T) {
	n, trims := newTrimNode(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Hour}, trimmed)
	mustCreate(t, n, "sb1")
	uncalled(t, n, "sb1", 40*time.Minute)
	lastTrim(n, "sb1", 50*time.Minute)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)
	trimEnded(t, n, "sb1")
	wantTrims(t, trims, 1)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	wantTrims(t, trims, 1)
	if s, _ := n.Get("sb1"); time.Since(s.LastActive) < 40*time.Minute {
		t.Errorf("the trim counts as a call: last active %s ago", time.Since(s.LastActive))
	}
}

// What a trim can answer other than that it worked; the pause comes all the same.
func TestTrimThatDoesNotWork(t *testing.T) {
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		again  int32 // trims after a second pause
	}{
		"it fails": {func(w http.ResponseWriter, _ *http.Request) {
			writeErr(w, http.StatusInternalServerError, context.DeadlineExceeded)
		}, 2},
		"a disk without discards": {func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, proto.TrimResponse{})
		}, 1},
		"an older agent": {http.NotFound, 1},
	} {
		t.Run(name, func(t *testing.T) {
			n, trims := newTrimNode(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Hour}, c.answer)
			mustCreate(t, n, "sb1")
			for round := range 2 {
				uncalled(t, n, "sb1", 40*time.Minute)
				lastTrim(n, "sb1", 50*time.Minute)
				n.reap(t.Context())
				trimEnded(t, n, "sb1")
				n.reap(t.Context())
				wantState(t, n, "sb1", proto.StatePaused)
				if round == 0 {
					wantTrims(t, trims, 1)
					if _, err := n.Resume(t.Context(), "sb1"); err != nil {
						t.Fatal(err)
					}
				}
			}
			wantTrims(t, trims, c.again)
		})
	}
}

// hangs answers a trim only when its caller is gone, which the server notices
// once it has read the request.
func hangs(_ http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

func TestTrimThatHangs(t *testing.T) {
	n, trims := newTrimNode(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Hour}, hangs)
	mustCreate(t, n, "sb1")
	uncalled(t, n, "sb1", 40*time.Minute)
	lastTrim(n, "sb1", 50*time.Minute)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)
	for deadline := time.Now().Add(10 * time.Second); trims.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no trim")
		}
	}

	// Nobody waits for it: neither a call nor a client's pause.
	start := time.Now()
	e, err := n.acquire(t.Context(), "sb1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.guestCli.Status(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > trimPauseLimit {
		t.Errorf("a call and a pause took %s beside a trim", took)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}

	// The idle pause waits, but not for ever.
	uncalled(t, n, "sb1", time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)
	e.op.Lock()
	e.trim.waiting = time.Now().Add(-trimWait)
	e.op.Unlock()
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	wantTrims(t, trims, 1)
}

func TestTrimNowAndThen(t *testing.T) {
	n, trims := newTrimNode(t, Config{HibernateAfter: time.Hour}, trimmed)
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	tick := func(want int32) {
		t.Helper()
		n.reap(t.Context())
		trimEnded(t, n, "sb1")
		wantTrims(t, trims, want)
	}
	tick(0) // it is new
	uncalled(t, n, "sb1", 5*time.Hour)
	idle := e.idleSince()
	lastTrim(n, "sb1", trimEvery)
	tick(1)
	tick(1) // not again so soon
	wantState(t, n, "sb1", proto.StateRunning)
	if !e.idleSince().Equal(idle) || e.open.Load() != 0 {
		t.Error("a trim counts as activity: it would keep the sandbox awake")
	}

	// One that is paused stays so, and has no trim.
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	lastTrim(n, "sb1", 2*trimEvery)
	tick(1)
	wantState(t, n, "sb1", proto.StatePaused)
}

// A client's pause has a short trim before it, unless the disk is new.
func TestTrimForAClientsPause(t *testing.T) {
	for name, c := range map[string]struct {
		hibernate time.Duration
		last      time.Duration
		answer    http.HandlerFunc
		want      int32
	}{
		"new":              {time.Hour, 0, trimmed, 0},
		"used":             {time.Hour, trimFresh, trimmed, 1},
		"the trim hangs":   {time.Hour, trimFresh, hangs, 1},
		"never hibernates": {0, trimFresh, trimmed, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n, trims := newTrimNode(t, Config{HibernateAfter: c.hibernate}, c.answer)
			mustCreate(t, n, "sb1")
			lastTrim(n, "sb1", c.last)
			start := time.Now()
			if _, err := n.Pause(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took > 5*trimPauseLimit {
				t.Errorf("the pause took %s", took)
			}
			wantState(t, n, "sb1", proto.StatePaused)
			wantTrims(t, trims, c.want)
		})
	}
}

// A node that never hibernates pauses an idle sandbox at once.
func TestNoTrimWithoutHibernation(t *testing.T) {
	n, trims := newTrimNode(t, Config{IdleTimeout: time.Minute}, trimmed)
	mustCreate(t, n, "sb1")
	uncalled(t, n, "sb1", 40*time.Minute)
	lastTrim(n, "sb1", 50*time.Minute)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	wantTrims(t, trims, 0)
}

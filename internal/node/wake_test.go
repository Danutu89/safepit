package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// asleep makes the reaper pause sb1, last called idle ago.
func asleep(t *testing.T, n *Node, idle time.Duration) {
	t.Helper()
	uncalled(t, n, "sb1", idle)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
}

func wakeAhead(t *testing.T, n *Node, want string) {
	t.Helper()
	wakeAheadAs(t, n, false, want)
}

// wakeAheadAs is wakeAhead as a client that asked for it (asked) or as the
// gateway that guesses.
func wakeAheadAs(t *testing.T, n *Node, asked bool, want string) {
	t.Helper()
	if s, err := n.WakeAhead(t.Context(), "sb1", asked); err != nil || s.State != want {
		t.Fatalf("wake ahead: %+v (%v), want it %s", s, err, want)
	}
	wantState(t, n, "sb1", want)
}

// A wake that nobody asked for is not a call: without one after it the sandbox
// pauses again after its usual time, and stays so until somebody uses it.
func TestWakeAheadIsNotACall(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Minute})
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	asleep(t, n, time.Hour)
	last := e.idleSince()

	wakeAhead(t, n, proto.StateRunning)
	if !e.idleSince().Equal(last) {
		t.Errorf("last called at %s, want still %s", e.idleSince(), last)
	}
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning) // the call may still come

	e.aheadAt = time.Now().Add(-time.Minute).UnixNano()
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	wakeAhead(t, n, proto.StatePaused) // a client that opens a session now and then

	if e, err := n.acquire(t.Context(), "sb1"); err != nil {
		t.Fatal(e, err)
	}
	asleep(t, n, time.Hour)
	wakeAhead(t, n, proto.StateRunning)
}

// It doesn't put off the delete of a sandbox that nobody uses.
func TestWakeAheadDoesNotPutOffTheDelete(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	createIdle(t, n, "sb1", proto.IdleLimits{IdlePauseSec: 60, IdleDeleteSec: 600})
	e, _ := n.get("sb1")
	asleep(t, n, time.Hour)
	wakeAhead(t, n, proto.StateRunning)
	e.aheadAt = time.Now().Add(-time.Minute).UnixNano()
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	if err := n.ExpireIdle(t.Context(), "sb1", 10*time.Minute); err != nil {
		t.Errorf("delete for being idle: %v", err)
	}
}

// A client that asks wakes what a call would, also what came back from disk, but
// not what a client paused. It is still not a call, and it still happens once.
func TestAskedWakeAhead(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wakeAheadAs(t, n, true, proto.StatePaused)
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	asleep(t, n, time.Hour)
	wakeAheadAs(t, n, true, proto.StateRunning)

	uncalled(t, n, "sb1", time.Hour)
	e.aheadAt = time.Now().Add(-time.Minute).UnixNano()
	n.reap(t.Context())
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
	wakeAheadAs(t, n, true, proto.StateHibernated) // nothing called it since

	if _, err := n.acquire(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	asleep(t, n, time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
	last := e.idleSince()
	wakeAheadAs(t, n, true, proto.StateRunning)
	if !e.idleSince().Equal(last) {
		t.Errorf("last called at %s, want still %s", e.idleSince(), last)
	}
}

// Only what the node paused by itself: not what a client paused, and nothing
// that has to come back from disk.
func TestWakeAheadLeavesTheRestAsleep(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wakeAhead(t, n, proto.StatePaused)

	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	asleep(t, n, time.Hour)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil { // it means it
		t.Fatal(err)
	}
	wakeAhead(t, n, proto.StatePaused)

	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	asleep(t, n, time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
	wakeAhead(t, n, proto.StateHibernated)

	if _, err := n.WakeAhead(t.Context(), "sbnone", true); err == nil {
		t.Error("woke a sandbox that is not here")
	}
}

// A failed one costs nothing: the call after it tries again.
func TestCallAfterAFailedWakeAhead(t *testing.T) {
	n, rt := newHookNode(t, Config{IdleTimeout: time.Minute})
	mustCreate(t, n, "sb1")
	asleep(t, n, time.Hour)
	rt.onResume = func(context.Context, string) error { return errors.New("no") }
	if _, err := n.WakeAhead(t.Context(), "sb1", false); err == nil {
		t.Fatal("no error")
	}
	wantState(t, n, "sb1", proto.StatePaused)
	rt.onResume = nil
	if _, err := n.acquire(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantState(t, n, "sb1", proto.StateRunning)
}

// Many at once, with calls between them, resume the sandbox once; and whoever
// asked may be gone before it is over.
func TestWakeAheadOnce(t *testing.T) {
	n, rt := newHookNode(t, Config{IdleTimeout: time.Minute})
	mustCreate(t, n, "sb1")
	asleep(t, n, time.Hour)
	var resumes atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	rt.onResume = func(ctx context.Context, _ string) error {
		resumes.Add(1)
		cancel()
		time.Sleep(20 * time.Millisecond)
		return ctx.Err()
	}
	h := n.Handler()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path := "/internal/v1/sandboxes/sb1/wake-ahead"
			if i%2 == 1 {
				path += "?asked=1"
			}
			if i%4 == 3 {
				path = "/internal/v1/sandboxes/sb1/resume"
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "POST", path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	if got := resumes.Load(); got != 1 {
		t.Errorf("resumed %d times", got)
	}
	wantState(t, n, "sb1", proto.StateRunning)
}

package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// createIdle creates a sandbox with its own idle limits.
func createIdle(t *testing.T, n *Node, id string, l proto.IdleLimits) {
	t.Helper()
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, IdleLimits: l}); err != nil {
		t.Fatal(err)
	}
}

// uncalled makes the last call to a sandbox be d ago.
func uncalled(t *testing.T, n *Node, id string, d time.Duration) {
	t.Helper()
	e, ok := n.get(id)
	if !ok {
		t.Fatalf("no sandbox %s", id)
	}
	e.lastActive.Store(time.Now().Add(-d).UnixNano())
}

func wantState(t *testing.T, n *Node, id, want string) {
	t.Helper()
	if s, err := n.Get(id); err != nil || s.State != want {
		t.Fatalf("%s: %+v (%v), want it %s", id, s, err, want)
	}
}

func TestIdlePausePerSandbox(t *testing.T) {
	const never = 0
	for name, c := range map[string]struct {
		node  time.Duration
		limit proto.IdleLimits
		after time.Duration // when it pauses
	}{
		"the node's":                {time.Hour, proto.IdleLimits{}, time.Hour},
		"never":                     {0, proto.IdleLimits{}, never},
		"sooner than the node's":    {time.Hour, proto.IdleLimits{IdlePauseSec: 60}, time.Minute},
		"later than the node's":     {time.Minute, proto.IdleLimits{IdlePauseSec: 3600}, time.Hour},
		"on a node that has none":   {0, proto.IdleLimits{IdlePauseSec: 60}, time.Minute},
		"off on the node":           {-1, proto.IdleLimits{IdlePauseSec: 60}, time.Minute},
		"for the delete":            {0, proto.IdleLimits{IdleDeleteSec: 60}, time.Minute},
		"in time for the delete":    {time.Hour, proto.IdleLimits{IdleDeleteSec: 60}, time.Minute},
		"well before the delete":    {time.Minute, proto.IdleLimits{IdleDeleteSec: 3600}, time.Minute},
		"its own before the delete": {time.Hour, proto.IdleLimits{IdlePauseSec: 60, IdleDeleteSec: 3600}, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			n, _ := newHookNode(t, Config{IdleTimeout: c.node})
			createIdle(t, n, "sb1", c.limit)
			before := 1000 * time.Hour
			if c.after != never {
				before = c.after - 30*time.Second
			}
			uncalled(t, n, "sb1", before)
			n.reap(t.Context())
			wantState(t, n, "sb1", proto.StateRunning)
			if c.after == never {
				return
			}
			uncalled(t, n, "sb1", c.after)
			n.reap(t.Context())
			wantState(t, n, "sb1", proto.StatePaused)
		})
	}
}

// A copy gets the limits it is sent, not its source's.
func TestIdleLimitsOfCopies(t *testing.T) {
	ctx := t.Context()
	n, _ := newHookNode(t, Config{})
	createIdle(t, n, "sb1", proto.IdleLimits{IdlePauseSec: 3600})
	if _, err := n.ForkAs(ctx, "sb1", proto.NodeForkRequest{NewID: "sb2", IdleLimits: proto.IdleLimits{IdlePauseSec: 60}}); err != nil {
		t.Fatal(err)
	}
	snap, err := n.SnapshotForFork(ctx, "sb1", "sb3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{ID: "sb3", ManifestPrefix: snap.ManifestPrefix, IdleLimits: proto.IdleLimits{IdlePauseSec: 60}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		uncalled(t, n, id, time.Minute)
	}
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StateRunning)
	wantState(t, n, "sb2", proto.StatePaused)
	wantState(t, n, "sb3", proto.StatePaused)
}

func TestIdleLimitsSurviveARestart(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	createIdle(t, n, "sb1", proto.IdleLimits{IdlePauseSec: 60, IdleDeleteSec: 3600})
	hibernate(t, n, "sb1")

	n, _, _ = d.crashed(t).start(t, Config{})
	wantState(t, n, "sb1", proto.StateHibernated)
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if e, _ := n.get("sb1"); e.idle != (proto.IdleLimits{IdlePauseSec: 60, IdleDeleteSec: 3600}) {
		t.Errorf("limits after a restart: %+v", e.idle)
	}
	uncalled(t, n, "sb1", time.Minute)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
}

func TestExpireIdle(t *testing.T) {
	ctx := t.Context()
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	refused := func(why string, idle time.Duration) {
		t.Helper()
		if err := n.ExpireIdle(ctx, "sb1", idle); !errors.Is(err, errNotIdle) {
			t.Fatalf("%s: %v, want it refused", why, err)
		}
	}
	mustCreate(t, n, "sb1")
	uncalled(t, n, "sb1", time.Hour)
	refused("running", time.Minute)
	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	refused("called too recently", 2*time.Hour)
	refused("no limit", 0)
	refused("negative limit", -time.Hour)
	e, _ := n.get("sb1")
	e.op.Lock()
	refused("busy", time.Minute)
	e.op.Unlock()

	// The gateway saw it idle, and then somebody called.
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	refused("called meanwhile", time.Minute)
	wantState(t, n, "sb1", proto.StatePaused)

	// What the runtime can't destroy is the node's to try again.
	uncalled(t, n, "sb1", time.Hour)
	rt.onDestroy = func(context.Context, string) error { return errors.New("no") }
	if err := n.ExpireIdle(ctx, "sb1", time.Minute); err == nil || errors.Is(err, errNotIdle) {
		t.Fatalf("a failed destroy: %v", err)
	}
	rt.onDestroy = nil
	n.reap(ctx)
	if rt.isLive("sb1") {
		t.Error("still in the runtime")
	}
	if err := n.ExpireIdle(ctx, "sb1", time.Minute); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("deleted already: %v", err)
	}

	mustCreate(t, n, "sb2")
	hibernate(t, n, "sb2")
	uncalled(t, n, "sb2", time.Hour)
	if err := n.ExpireIdle(ctx, "sb2", time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := blobs(t, n, "sandboxes/"); len(got) != 0 {
		t.Errorf("left in the store: %v", got)
	}
}

// A job that runs for hours without a call: the sandbox stays, and once the job
// is over there is time to get its result.
func TestBackgroundWorkIsNotIdle(t *testing.T) {
	ctx := t.Context()
	n, _ := newHookNode(t, Config{})
	createIdle(t, n, "sb1", proto.IdleLimits{IdlePauseSec: 60, IdleDeleteSec: 600})
	e, _ := n.get("sb1")
	job, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: "exec sleep 60", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	uncalled(t, n, "sb1", 5*time.Hour)
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StateRunning)

	if err := e.guestCli.Kill(ctx, job.PID); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		st, err := e.guestCli.Status(ctx)
		if err == nil && st.Background == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job doesn't end: %+v %v", st, err)
		}
	}
	// The time it may be idle starts when the work ends: a service that restarts
	// is away for a moment.
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StateRunning)
	if s, _ := n.Get("sb1"); time.Since(s.LastActive) > time.Minute {
		t.Errorf("last active %s, though it was at work just now", s.LastActive)
	}
	e.busyAt.Store(time.Now().Add(-time.Minute).UnixNano())
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StatePaused)
	if err := n.ExpireIdle(ctx, "sb1", 10*time.Minute); !errors.Is(err, errNotIdle) {
		t.Fatalf("deleted right after its job: %v", err)
	}
	e.busyAt.Store(time.Now().Add(-10 * time.Minute).UnixNano())
	if err := n.ExpireIdle(ctx, "sb1", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
}

func TestExpireIdleHTTP(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	h := n.Handler()
	post := func(id, body string, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/internal/v1/sandboxes/"+id+"/expire-idle", strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", id, body, rec.Code, rec.Body, want)
		}
	}
	mustCreate(t, n, "sb1")
	uncalled(t, n, "sb1", time.Hour)
	post("sb1", `{"idle_sec":60}`, http.StatusConflict)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	post("sb1", `{`, http.StatusBadRequest)
	post("sb1", `{}`, http.StatusConflict) // no limit is not "at once"
	post("sb1", `{"idle_sec":7200}`, http.StatusConflict)
	wantState(t, n, "sb1", proto.StatePaused)
	post("sb1", `{"idle_sec":60}`, http.StatusNoContent)
	post("sb1", `{"idle_sec":60}`, http.StatusNotFound)
}

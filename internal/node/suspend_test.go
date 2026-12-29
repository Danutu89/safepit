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
)

func suspend(t *testing.T, n *Node, id string) {
	t.Helper()
	for range 2 { // the gateway may have lost the answer
		s, err := n.Suspend(t.Context(), id)
		if err != nil || s.State == proto.StateRunning || s.PauseReason != proto.PausedBySuspension {
			t.Fatalf("suspend %s: %+v (%v)", id, s, err)
		}
	}
}

// Nothing but the end of the suspension starts a sandbox, also in the next
// process of the node, and then it is as asleep as before.
func TestSuspendedSandboxStaysAsleep(t *testing.T) {
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, Config{})
	for _, id := range []string{"ran", "byuser", "asleep"} {
		createWithSecrets(t, n, id)
	}
	if _, err := n.Pause(t.Context(), "byuser"); err != nil {
		t.Fatal(err)
	}
	e, _ := n.get("asleep")
	e.op.Lock()
	err := n.pauseLocked(t.Context(), e)
	e.setPausedBy(proto.PausedByIdle)
	e.op.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context()) // hibernates the two that are paused
	for _, id := range []string{"ran", "byuser", "asleep"} {
		suspend(t, n, id)
	}

	refused := func(n *Node, id string) {
		t.Helper()
		ctx := t.Context()
		for what, try := range map[string]func() error{
			"a call":     func() error { _, err := n.acquire(ctx, id); return err },
			"a resume":   func() error { _, err := n.Resume(ctx, id); return err },
			"a fork":     func() error { _, err := n.Fork(ctx, id, id+"-copy"); return err },
			"a rebuild":  func() error { _, err := n.Rebuild(id, proto.RebuildRequest{}); return err },
			"a restore":  func() error { _, err := n.RestoreInPlace(ctx, id, "snap"); return err },
			"being idle": func() error { return n.ExpireIdle(ctx, id, time.Nanosecond) },
		} {
			if err := try(); !errors.Is(err, errSuspended) && !errors.Is(err, errNotIdle) {
				t.Errorf("%s of %s: %v", what, id, err)
			}
		}
		if s, err := n.WakeAhead(ctx, id, true); err != nil || s.State == proto.StateRunning {
			t.Errorf("wake ahead of %s: %+v (%v)", id, s, err)
		}
		if s, err := n.Get(id); err != nil || s.State == proto.StateRunning || s.PauseReason != proto.PausedBySuspension {
			t.Errorf("%s: %+v (%v)", id, s, err)
		}
	}
	n.reap(t.Context())
	for _, id := range []string{"ran", "byuser", "asleep"} {
		refused(n, id)
	}

	// The next process.
	n, _, log := disk.crashed(t).start(t, Config{})
	if strings.Contains(log, "level=ERROR") {
		t.Errorf("log: %s", log)
	}
	before := time.Now().Add(-time.Hour)
	for _, id := range []string{"ran", "byuser", "asleep"} {
		refused(n, id)
		e, _ := n.get(id)
		e.op.Lock()
		e.suspendedAt = before // for an hour by now
		e.op.Unlock()
		last := e.idleSince()
		s, err := n.Unsuspend(t.Context(), id)
		if err != nil || s.State != proto.StateHibernated {
			t.Fatalf("unsuspend %s: %+v (%v)", id, s, err)
		}
		if moved := s.LastActive.Sub(last); moved < time.Hour || moved > time.Hour+time.Minute {
			t.Errorf("%s: an hour of suspension moved its idle time by %s", id, moved)
		}
	}
	for _, id := range []string{"ran", "asleep"} {
		if _, err := n.acquire(t.Context(), id); err != nil {
			t.Errorf("a call after the suspension of %s: %v", id, err)
		}
	}
	if _, err := n.acquire(t.Context(), "byuser"); !errors.Is(err, errPausedByUser) {
		t.Errorf("a call to the one that a client had paused: %v", err)
	}
	if s, err := n.Resume(t.Context(), "byuser"); err != nil || s.State != proto.StateRunning {
		t.Errorf("its resume: %+v (%v)", s, err)
	}
	if s, err := n.Unsuspend(t.Context(), "ran"); err != nil || s.State != proto.StateRunning {
		t.Errorf("unsuspend of one that isn't suspended: %+v (%v)", s, err)
	}
}

// What a version from before suspensions reads of the record is a reason that it
// doesn't know, not a pause of a client; what this one can't read stays asleep.
func TestRecordedSuspension(t *testing.T) {
	e := &entry{pausedBy: proto.PausedByUser, suspendedAt: time.Unix(0, 1234)}
	if got := e.recordedPause(); got != "suspended/1234/user" {
		t.Errorf("recorded as %q", got)
	}
	for recorded, want := range map[string]struct {
		by        string
		suspended bool
	}{
		"":                    {"", false},
		"idle":                {"idle", false},
		"suspended/1234/user": {"user", true},
		"suspended/1234/":     {"", true},
		"suspended/x/idle":    {"idle", true},
	} {
		var e entry
		e.takePause(recorded)
		if e.pausedBy != want.by || e.suspendedAt.IsZero() == want.suspended {
			t.Errorf("%q: %q, suspended at %v", recorded, e.pausedBy, e.suspendedAt)
		}
	}
}

func TestSuspensionOverHTTP(t *testing.T) {
	n, _, _ := newHostDisk(t).start(t, Config{})
	createWithSecrets(t, n, "sb1")
	call := func(method, path string) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/internal/v1/sandboxes/"+path, nil)
		r.Header.Set(proto.HeaderNodeToken, n.currentToken())
		n.Handler().ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := call("PUT", "sb1/suspension"); code != http.StatusOK || !strings.Contains(body, `"pause_reason":"suspended"`) {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := call("POST", "sb1/resume"); code != http.StatusForbidden || !strings.Contains(body, proto.CodeOwnerSuspended) {
		t.Fatalf("resume: %d %s", code, body)
	}
	if code, body := call("DELETE", "sb1/suspension"); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := call("POST", "sb1/resume"); code != http.StatusOK {
		t.Fatalf("resume: %d %s", code, body)
	}
}

// The gateway counts what hibernated sandboxes take in the store.
func TestStoredBytes(t *testing.T) {
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	if got := n.storedBytes(); got == nil || len(got) != 0 {
		t.Fatalf("a running sandbox takes %v", got)
	}
	hibernate(t, n, "sb1")
	size := n.storedBytes()["sb1"]
	if size <= 0 {
		t.Fatalf("a hibernated one takes %v", n.storedBytes())
	}
	next, _, _ := disk.crashed(t).start(t, Config{})
	next.reap(t.Context())
	if got := next.storedBytes()["sb1"]; got != size {
		t.Errorf("after a restart %d, it was %d", got, size)
	}
	if _, err := n.Resume(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := n.storedBytes(); len(got) != 0 {
		t.Errorf("awake it takes %v", got)
	}
}

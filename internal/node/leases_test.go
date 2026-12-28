package node

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func mustLease(t *testing.T, n *Node, id, lease string) *proto.Lease {
	t.Helper()
	l, err := n.PutLease(t.Context(), id, lease, 60)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// endLease makes a lease have ended ago.
func endLease(t *testing.T, n *Node, id, lease string, ago time.Duration) {
	t.Helper()
	e, err := n.lock(id)
	if err != nil {
		t.Fatal(err)
	}
	defer e.op.Unlock()
	e.leases.until[lease] = time.Now().Add(-ago)
}

func TestLeaseKeepsASandboxAwake(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Minute})
	mustCreate(t, n, "sb1")
	l := mustLease(t, n, "sb1", "turn-1")
	if left := time.Until(l.ExpiresAt); l.ID != "turn-1" || l.SandboxID != "sb1" || l.TTLSec != 60 || left > time.Minute || left < 50*time.Second {
		t.Errorf("lease: %+v", l)
	}
	mustLease(t, n, "sb1", "turn-2")
	uncalled(t, n, "sb1", time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)
	if err := n.ExpireIdle(t.Context(), "sb1", time.Minute); !errors.Is(err, errNotIdle) {
		t.Errorf("delete for being idle: %v", err)
	}

	// One is enough.
	if err := n.DeleteLease("sb1", "turn-1"); err != nil {
		t.Fatal(err)
	}
	uncalled(t, n, "sb1", time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)

	// Being idle counts from the end of the last one.
	endLease(t, n, "sb1", "turn-2", 30*time.Second)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)
	mustLease(t, n, "sb1", "turn-2")
	uncalled(t, n, "sb1", time.Hour)
	endLease(t, n, "sb1", "turn-2", 2*time.Minute)
	e, _ := n.get("sb1")
	e.busyAt.Store(0)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
	if s, _ := n.Get("sb1"); s.PauseReason != proto.PausedByIdle {
		t.Errorf("pause reason %q", s.PauseReason)
	}
	if err := n.DeleteLease("sb1", "turn-2"); err != nil { // again, and it wakes nothing
		t.Error(err)
	}
	wantState(t, n, "sb1", proto.StatePaused)
}

func TestLeaseWakesOnlyWhatTheReaperPaused(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Minute})
	mustCreate(t, n, "sb1")
	asleep(t, n, time.Hour)
	mustLease(t, n, "sb1", "a")
	wantState(t, n, "sb1", proto.StateRunning)

	if _, err := n.Pause(t.Context(), "sb1"); err != nil { // a lease does not stop a client
		t.Fatal(err)
	}
	wantState(t, n, "sb1", proto.StatePaused)
	if _, err := n.PutLease(t.Context(), "sb1", "a", 60); !errors.Is(err, errPausedByUser) {
		t.Errorf("a lease on what a client paused: %v", err)
	}
	wantState(t, n, "sb1", proto.StatePaused)
}

func TestLeaseRequests(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	do := func(method, id, lease, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest(method, "/internal/v1/sandboxes/"+id+"/leases/"+lease, strings.NewReader(body)))
		return w
	}
	for _, c := range []struct {
		method, id, lease, body string
		want                    int
	}{
		{"PUT", "sb1", "a", `{"ttl_sec":30}`, 200},
		{"PUT", "sb1", "a", `{"ttl_sec":3600}`, 200},
		{"PUT", "sb1", "a", `{"ttl_sec":29}`, 400},
		{"PUT", "sb1", "a", `{"ttl_sec":3601}`, 400},
		{"PUT", "sb1", "a", `{}`, 400},
		{"PUT", "sb1", "a", `x`, 400},
		{"PUT", "sb1", "a%20b", `{"ttl_sec":30}`, 400},
		{"PUT", "sb1", strings.Repeat("a", 65), `{"ttl_sec":30}`, 400},
		{"PUT", "sbnone", "a", `{"ttl_sec":30}`, 404},
		{"DELETE", "sb1", "a", "", 204},
		{"DELETE", "sb1", "a", "", 204},
		{"DELETE", "sbnone", "a", "", 404},
	} {
		if w := do(c.method, c.id, c.lease, c.body); w.Code != c.want {
			t.Errorf("%s %s %s %s: %d %s, want %d", c.method, c.id, c.lease, c.body, w.Code, w.Body, c.want)
		}
	}
	for i := range maxLeases {
		mustLease(t, n, "sb1", fmt.Sprint(i))
	}
	if w := do("PUT", "sb1", "more", `{"ttl_sec":30}`); w.Code != http.StatusConflict {
		t.Errorf("one lease too many: %d %s", w.Code, w.Body)
	}
	mustLease(t, n, "sb1", "0") // a renewal takes no room
	endLease(t, n, "sb1", "1", time.Second)
	mustLease(t, n, "sb1", "more")
}

// Renewals, ends and reaps at once: the sandbox runs as long as one lease is
// there from beginning to end.
func TestLeasesAtOnce(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Nanosecond})
	mustCreate(t, n, "sb1")
	mustLease(t, n, "sb1", "kept")
	stop := make(chan struct{})
	var reaper, callers sync.WaitGroup
	goIn(&reaper, func() {
		for {
			select {
			case <-stop:
				return
			default:
				n.reap(t.Context())
				if s, err := n.Get("sb1"); err != nil || s.State != proto.StateRunning {
					t.Errorf("with a lease: %+v (%v)", s, err)
					return
				}
			}
		}
	})
	for i := range 8 {
		goIn(&callers, func() {
			for j := range 30 {
				id := fmt.Sprint((i + j) % 4)
				if _, err := n.PutLease(t.Context(), "sb1", id, 30); err != nil {
					t.Error(err)
				}
				if err := n.DeleteLease("sb1", id); err != nil {
					t.Error(err)
				}
			}
		})
	}
	callers.Wait()
	close(stop)
	reaper.Wait()
	if err := n.DeleteLease("sb1", "kept"); err != nil {
		t.Fatal(err)
	}
	e, _ := n.get("sb1")
	e.busyAt.Store(0)
	uncalled(t, n, "sb1", time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
}

// What a client paused stays so through hibernation and a new node process; what
// the reaper paused wakes on the first call.
func TestPauseReasonOutlivesTheNode(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	mustCreate(t, n, "sb2")
	uncalled(t, n, "sb2", time.Hour)
	n.reap(t.Context())
	n.reap(t.Context())
	wantState(t, n, "sb2", proto.StateHibernated)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
	n.Close()

	n, _, _ = d.start(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Hour})
	for id, want := range map[string]string{"sb1": proto.PausedByUser, "sb2": proto.PausedByIdle} {
		if s, err := n.Get(id); err != nil || s.PauseReason != want {
			t.Errorf("%s after a restart: %+v (%v), want it paused by %s", id, s, err, want)
		}
	}
	if _, err := n.acquire(t.Context(), "sb1"); !errors.Is(err, errPausedByUser) {
		t.Errorf("a call to sb1: %v", err)
	}
	wantState(t, n, "sb1", proto.StateHibernated)
	if _, err := n.acquire(t.Context(), "sb2"); err != nil {
		t.Errorf("a call to sb2: %v", err)
	}
	// A client that pauses what the reaper had put away means it as well.
	uncalled(t, n, "sb2", time.Hour)
	n.reap(t.Context())
	wantState(t, n, "sb2", proto.StatePaused)
	if s, err := n.Pause(t.Context(), "sb2"); err != nil || s.PauseReason != proto.PausedByUser {
		t.Errorf("pause of what is asleep: %+v (%v)", s, err)
	}
	if _, err := n.acquire(t.Context(), "sb2"); !errors.Is(err, errPausedByUser) {
		t.Errorf("a call to sb2: %v", err)
	}
	for _, id := range []string{"sb1", "sb2"} {
		if s, err := n.Resume(t.Context(), id); err != nil || s.State != proto.StateRunning || s.PauseReason != "" {
			t.Errorf("resume %s: %+v (%v)", id, s, err)
		}
		if _, err := n.acquire(t.Context(), id); err != nil {
			t.Errorf("a call after a resume: %v", err)
		}
	}
}

// A copy interrupts the pause of a client only as long as it takes.
func TestForkKeepsTheSourcePaused(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: time.Minute, HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	for i, state := range []string{proto.StatePaused, proto.StateHibernated} {
		if state == proto.StateHibernated {
			n.reap(t.Context())
		}
		wantState(t, n, "sb1", state)
		if _, err := n.Fork(t.Context(), "sb1", fmt.Sprintf("sbf%d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := n.SnapshotForFork(t.Context(), "sb1", fmt.Sprintf("sbg%d", i)); err != nil {
			t.Fatal(err)
		}
		if s, _ := n.Get("sb1"); s.State == proto.StateRunning || s.PauseReason != proto.PausedByUser {
			t.Errorf("the source of a fork made while %s: %+v", state, s)
		}
		if s, _ := n.Get(fmt.Sprintf("sbf%d", i)); s.State != proto.StateRunning || s.PauseReason != "" {
			t.Errorf("the fork: %+v", s)
		}
	}
}

// Through the node's API a call to what a client paused says why.
func TestCallToWhatAClientPaused(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"GET", "/guest/v1/status"}, {"POST", "/guest/v1/exec"}, {"GET", "/preview/80/"}, {"PUT", "/leases/a"}, {"POST", "/rebuild"}} {
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest(c[0], "/internal/v1/sandboxes/sb1"+c[1], strings.NewReader(`{"ttl_sec":30}`)))
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"sandbox_paused"`) {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	wantState(t, n, "sb1", proto.StatePaused)
}

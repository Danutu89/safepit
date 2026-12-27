package node

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// A guest that doesn't answer is asked less and less often, with one line in the
// log, and is paused as any other once it answers again.
func TestAutoPauseAsksASilentGuestLessOften(t *testing.T) {
	ctx := t.Context()
	n, rt := newHookNode(t, Config{IdleTimeout: time.Minute})
	var out bytes.Buffer
	n.log = slog.New(slog.NewTextHandler(&out, nil))
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	e.guestRT.CloseIdleConnections()
	uncalled(t, n, "sb1", time.Hour)
	asked := 0
	rt.dial = func(context.Context) (net.Conn, error) {
		asked++
		return nil, errors.New("silent")
	}

	n.reap(ctx)
	n.reap(ctx) // too soon
	if asked != 1 {
		t.Fatalf("asked %d times, want 1", asked)
	}
	var pauses []time.Duration
	for range 7 {
		pauses = append(pauses, e.silence.pause)
		e.silence.next = time.Time{}
		n.reap(ctx)
	}
	if asked != 8 {
		t.Fatalf("asked %d times, want 8", asked)
	}
	for i, p := range pauses[1:] {
		if want := min(2*pauses[i], maxSilencePause); p != want {
			t.Errorf("pauses %v: number %d is not %s", pauses, i+1, want)
		}
	}
	if e.silence.pause != maxSilencePause {
		t.Errorf("the last pause is %s", e.silence.pause)
	}
	wantState(t, n, "sb1", proto.StateRunning)
	if c := strings.Count(out.String(), "level=WARN"); c != 1 {
		t.Errorf("%d warnings, want 1:\n%s", c, out.String())
	}

	rt.dial = nil
	e.silence.next = time.Time{}
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StatePaused)
	if !strings.Contains(out.String(), "answers again") || e.silence != (silence{}) {
		t.Errorf("after an answer: %+v\n%s", e.silence, out.String())
	}
}

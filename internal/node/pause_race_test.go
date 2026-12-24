package node

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// dialHookRuntime is the local runtime with a hook in front of each dial.
type dialHookRuntime struct {
	*runtime.Local
	onDial func(id string)
}

func (r *dialHookRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	if r.onDial != nil {
		r.onDial(id)
	}
	return r.Local.Dial(ctx, id, port)
}

// TestPauseWaitsForARequestOnItsWay: a request resumes a paused sandbox, so a
// pause that comes between that and its connection to the guest must not make
// it fail.
func TestPauseWaitsForARequestOnItsWay(t *testing.T) {
	for _, tc := range []struct{ name, method, path, body, want string }{
		{"exec", "POST", "/guest/v1/exec", `{"shell":"echo ran >> log; cat log"}`, `"stdout":"ran\n"`},
		{"preview", "GET", "/preview/1/", "", "nothing listening on port 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, err := runtime.NewLocal("")
			if err != nil {
				t.Fatal(err)
			}
			rt := &dialHookRuntime{Local: local}
			n := New(Config{Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			t.Cleanup(func() { n.Close() })
			n.SetToken("tok")
			mustCreate(t, n, "sb1")
			e, _ := n.get("sb1")
			e.guestRT.CloseIdleConnections() // the request has to dial

			paused := make(chan error, 1)
			rt.onDial = func(id string) {
				rt.onDial = nil
				done := make(chan struct{})
				go func() {
					_, err := n.Pause(context.Background(), id)
					close(done)
					paused <- err
				}()
				select {
				case <-done:
				case <-time.After(100 * time.Millisecond): // it waits, as it should
				}
			}
			req := httptest.NewRequest(tc.method, "/internal/v1/sandboxes/sb1"+tc.path, strings.NewReader(tc.body))
			req.Header.Set(proto.HeaderNodeToken, "tok")
			rec := httptest.NewRecorder()
			n.Handler().ServeHTTP(rec, req)
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("answer %d %s, want one with %q", rec.Code, rec.Body, tc.want)
			}
			if err := <-paused; err != nil {
				t.Fatal(err)
			}
			if st := e.state.get(); st != proto.StatePaused {
				t.Fatalf("state after the pause: %s", st)
			}
		})
	}
}

// TestSilentGuestDoesNotHoldUpADelete: a guest that never takes the connection
// of a request keeps the sandbox locked for maxHandover at most.
func TestSilentGuestDoesNotHoldUpADelete(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	e.guestRT.CloseIdleConnections()
	dialing := make(chan struct{})
	rt.dial = func(ctx context.Context) (net.Conn, error) {
		close(dialing)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan struct{})
	go func() {
		defer close(served)
		req := httptest.NewRequestWithContext(ctx, "GET", "/internal/v1/sandboxes/sb1/guest/v1/status", nil)
		req.Header.Set(proto.HeaderNodeToken, "tok")
		n.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-dialing
	begin := time.Now()
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > maxHandover+3*time.Second {
		t.Errorf("the delete took %s", d)
	}
	cancel()
	<-served
}

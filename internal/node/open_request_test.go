package node

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// execOver sends a command to sb1 the way the gateway does.
func execOver(ctx context.Context, n *Node, shell string) <-chan *httptest.ResponseRecorder {
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequestWithContext(ctx, "POST", "/internal/v1/sandboxes/sb1/guest/v1/exec",
			strings.NewReader(fmt.Sprintf(`{"shell":%q}`, shell)))
		req.Header.Set(proto.HeaderNodeToken, "tok")
		rec := httptest.NewRecorder()
		n.Handler().ServeHTTP(rec, req)
		answer <- rec
	}()
	return answer
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// startWaiting starts a command that ends when the file go is there.
func startWaiting(t *testing.T, ctx context.Context, n *Node) (answer <-chan *httptest.ResponseRecorder, end func()) {
	t.Helper()
	dir := t.TempDir()
	started, goes := filepath.Join(dir, "started"), filepath.Join(dir, "go")
	answer = execOver(ctx, n, fmt.Sprintf("touch '%s'; while [ ! -e '%s' ]; do sleep 0.01; done; echo ran", started, goes))
	waitFor(t, "the command didn't start", func() bool { _, err := os.Stat(started); return err == nil })
	return answer, func() {
		if err := os.WriteFile(goes, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
}

// Hibernation destroys the VM, and with it the connection of a request that was
// open when the sandbox was paused: it has to wait for the answer.
func TestOpenRequestIsNotHibernated(t *testing.T) {
	ctx := t.Context()
	n, _ := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	answer, end := startWaiting(t, ctx, n)
	defer end()

	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StatePaused)

	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	end()
	if rec := <-answer; rec.Code != 200 || !strings.Contains(rec.Body.String(), `"stdout":"ran\n"`) {
		t.Fatalf("answer %d %s", rec.Code, rec.Body)
	}
	hibernate(t, n, "sb1")
}

// Nobody resumes it: the call fails in the end instead of waiting for ever.
func TestForgottenPauseHibernatesInTheEnd(t *testing.T) {
	n, _ := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	answer, end := startWaiting(t, t.Context(), n)
	defer end()
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	e, _ := n.get("sb1")
	e.op.Lock()
	e.pausedAt = time.Now().Add(-openGrace)
	e.op.Unlock()
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
	if rec := <-answer; rec.Code != 502 {
		t.Fatalf("answer %d %s", rec.Code, rec.Body)
	}
}

// A caller that went away waits for nothing: its sandbox hibernates.
func TestAbandonedRequestDoesNotKeepMemory(t *testing.T) {
	n, _ := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	ctx, cancel := context.WithCancel(t.Context())
	answer, end := startWaiting(t, ctx, n)
	defer end()
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-answer
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateHibernated)
}

// A request that failed gives its place up once, though done is called again.
func TestFailedRequestIsNotOpen(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	e.guestRT.CloseIdleConnections()
	rt.dial = func(context.Context) (net.Conn, error) { return nil, net.ErrClosed }
	if rec := <-execOver(t.Context(), n, "true"); rec.Code != 502 {
		t.Fatalf("answer %d %s", rec.Code, rec.Body)
	}
	rt.dial = nil
	if got := e.open.Load(); got != 0 {
		t.Fatalf("%d requests open", got)
	}
	hibernate(t, n, "sb1")
}

// heldConn sends nothing until it is let go.
type heldConn struct {
	net.Conn
	held chan struct{} // closed at the first write
	once *sync.Once
	let  chan struct{}
}

func (c heldConn) Write(b []byte) (int, error) {
	c.once.Do(func() { close(c.held) })
	<-c.let
	return c.Conn.Write(b)
}

// A request that has its connection but has not reached the guest's counter yet
// is work too: the sandbox must not fall asleep under it.
func TestAutoPauseSeesARequestTheGuestHasNot(t *testing.T) {
	ctx := t.Context()
	n, rt := newHookNode(t, Config{IdleTimeout: time.Minute})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	e, _ := n.get("sb1")
	e.guestRT.CloseIdleConnections()
	held, let := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(let) })
	defer letGo()
	rt.dial = func(ctx context.Context) (net.Conn, error) {
		rt.dial = nil
		c, err := rt.bindRuntime.Dial(ctx, "sb1", proto.VsockControlPort)
		return heldConn{c, held, new(sync.Once), let}, err
	}
	answer := execOver(ctx, n, "echo ran")
	<-held
	uncalled(t, n, "sb1", time.Hour)
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StateRunning)
	letGo()
	if rec := <-answer; rec.Code != 200 {
		t.Fatalf("answer %d %s", rec.Code, rec.Body)
	}
	uncalled(t, n, "sb1", time.Hour)
	e.busyAt.Store(time.Now().Add(-time.Hour).UnixNano())
	n.reap(ctx)
	wantState(t, n, "sb1", proto.StatePaused)
}

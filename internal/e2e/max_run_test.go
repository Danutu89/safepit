package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What a client types has a sandbox run on, up to the most. Then it sleeps with
// all that runs in it, and the next call has it go on.
func TestTheEndOfARun(t *testing.T) {
	h := startHA(t, haOpts{})
	reaps := make(chan struct{})
	go func() { defer close(reaps); h.node.Run(h.ctx) }()
	t.Cleanup(func() { h.cancel(); <-reaps })
	id := createSandbox(t, h.apiA)
	ownerIs(t, h, store.OwnerChange{Limits: &store.OwnerLimits{MaxRun: &proto.MaxRun{StartSec: 3, MostSec: 8}}})
	get := func(a *api) (sb proto.Sandbox) {
		t.Helper()
		if code := a.do("GET", "/v1/sandboxes/"+id, nil, &sb); code != http.StatusOK {
			t.Fatal(code)
		}
		return sb
	}
	// The GET has the node told, so that this is when the run begins.
	began := time.Now()
	first := get(h.apiA).RunEndsAt
	if first == nil || first.Sub(began) > 4*time.Second {
		t.Fatalf("it ends at %v", first)
	}

	p, err := h.apiB.openPTY(id, proto.PTYStartRequest{Cmd: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	cut := make(chan time.Duration, 1)
	go func() {
		p.Run(func([]byte) error { return nil })
		cut <- time.Since(began)
	}()
	waits := make(chan int, 1)
	time.AfterFunc(7*time.Second, func() { // over the end
		code, _ := h.apiA.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: "sleep 3; echo done > /tmp/waited-" + id})
		waits <- code
	})
	var after time.Duration
	for after == 0 {
		if time.Since(began) > 20*time.Second {
			t.Fatal("the terminal is still open")
		}
		select {
		case after = <-cut:
		case <-time.After(500 * time.Millisecond):
			p.Write([]byte("x\n"))
		}
	}
	if after < 7*time.Second || after > 12*time.Second {
		t.Errorf("the terminal was cut after %s, want 8", after)
	}
	var sb proto.Sandbox
	waitFor(t, 5*time.Second, "its pause", func() bool { sb = get(h.apiB); return sb.State != proto.StateRunning })
	if sb.PauseReason != proto.PausedByMaxRun || sb.RunEndsAt != nil {
		t.Errorf("%+v", sb)
	}

	if code, b := h.apiB.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: "true"}); code != http.StatusOK {
		t.Fatalf("the next call: %d %s", code, b)
	}
	if end := get(h.apiA).RunEndsAt; end == nil || time.Until(*end) < time.Second {
		t.Errorf("another run ends at %v", end)
	}
	select {
	case code := <-waits:
		if code != http.StatusOK {
			t.Errorf("a command whose caller waits: %d", code)
		}
	case <-time.After(20 * time.Second):
		t.Error("a command whose caller waits did not go on")
	}
}

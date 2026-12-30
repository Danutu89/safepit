package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// From the moment that it stops, the gateway starts no sandbox that waited and
// destroys none whose time is over: the node is about to go.
func TestDrainStartsNothing(t *testing.T) {
	st := store.NewMemory()
	s, n := queueServer(t, st, func(c *Config) { c.ReaperInterval = 10 * time.Millisecond })
	s.most("a", 1)
	first := s.make("a", `{}`)
	s.queued("a", "")
	s.Drain(t.Context())

	two, past := 2, time.Now().Add(-time.Minute)
	if _, err := st.SetOwner(t.Context(), "a", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: &two}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSandboxExpiry(t.Context(), first, &past); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // both look every 10 ms
	if made := n.order(); len(made) != 1 {
		t.Errorf("started during the stop: %v", made)
	}
	if n.dropped(first) {
		t.Error("destroyed during the stop")
	}
}

func TestDrainWaitsForWhatIsUnderWay(t *testing.T) {
	var s Server
	s.loopCtx, s.loopCancel = context.WithCancel(t.Context())
	request := func(method, path string, preview bool) (func(), bool) {
		return s.admit(httptest.NewRecorder(), httptest.NewRequest(method, path, nil), preview)
	}
	exec, _ := request("POST", "/v1/sandboxes/x/exec", false)
	call, _ := request("POST", "/mcp/x", false)
	for _, r := range []struct {
		method, path string
		preview      bool
	}{{"GET", "/v1/sandboxes/x/pty", false}, {"HEAD", "/v1/sandboxes", false}, {"POST", "/", true}, {"GET", "/", true}} {
		if _, ok := request(r.method, r.path, r.preview); !ok {
			t.Errorf("%+v refused", r)
		}
	}
	if n := s.UnderWay(); n != 2 {
		t.Errorf("%d under way, want 2", n)
	}

	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	s.Drain(short)
	if short.Err() == nil {
		t.Fatal("it did not wait")
	}
	for _, r := range [][2]string{{"POST", "/v1/sandboxes"}, {"GET", "/v1/sandboxes"}, {"GET", "/healthz"}} {
		rec := httptest.NewRecorder()
		if _, ok := s.admit(rec, httptest.NewRequest(r[0], r[1], nil), false); ok || rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%v: let in %v, %d", r, ok, rec.Code)
		}
	}
	if _, ok := request("GET", "/", true); ok {
		t.Error("a preview was let in")
	}
	if _, ok := request("POST", "/internal/v1/nodes/n/heartbeat", false); !ok {
		t.Error("the node was refused")
	}

	ended := make(chan struct{})
	go func() { s.Drain(context.Background()); close(ended) }()
	exec()
	select {
	case <-ended:
		t.Fatal("it did not wait for the second")
	case <-time.After(20 * time.Millisecond):
	}
	call()
	<-ended
	s.Drain(context.Background()) // at once
}

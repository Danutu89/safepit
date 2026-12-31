package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

const outOfMemory = "it ran out of memory (576 MiB)"

func call(n *Node, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	n.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/internal/v1/"+path, strings.NewReader("{}")))
	return rec
}

func TestSandboxThatEndedIsGone(t *testing.T) {
	n, rt := newHookNode(t, Config{Capacity: 2})
	mustCreate(t, n, "sb1")
	mustCreate(t, n, "alive")
	rt.end("sb1", outOfMemory)

	want := "sandbox sb1 was lost: " + outOfMemory
	for _, c := range [][2]string{
		{"GET", "sandboxes/sb1/guest/v1/status"},
		{"GET", "sandboxes/sb1/preview/3000/"},
		{"POST", "sandboxes/sb1/pause"},
		{"POST", "sandboxes/sb1/resume"},
		{"GET", "sandboxes/sb1"},
	} {
		rec := call(n, c[0], c[1])
		var e proto.Error
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != http.StatusGone || e.Error != want {
			t.Errorf("%s %s: %d %q, want 410 %q", c[0], c[1], rec.Code, e.Error, want)
		}
	}
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb2"}); err == nil {
		t.Fatal("its place is free before it is destroyed")
	}

	var held proto.HeldSandboxes
	if err := json.Unmarshal(call(n, "GET", "held").Body.Bytes(), &held); err != nil {
		t.Fatal(err)
	}
	if held.SandboxIDs == nil || !slices.Equal(*held.SandboxIDs, []string{"alive"}) || held.Ended["sb1"] != outOfMemory || len(held.Ended) != 1 {
		t.Errorf("held = %+v", held)
	}
	if l := n.List(); len(l) != 1 || l[0].ID != "alive" {
		t.Errorf("list = %+v", l)
	}

	n.reap(t.Context())
	if rt.isLive("sb1") || !rt.isLive("alive") {
		t.Error("the reaper destroys what ended, and only that")
	}
	mustCreate(t, n, "sb2")
	if rec := call(n, "GET", "sandboxes/sb1/guest/v1/status"); rec.Code != http.StatusGone {
		t.Errorf("after the reaper: %d, want 410", rec.Code)
	}
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Errorf("destroy: %v", err)
	}
	if err := n.Destroy(t.Context(), "never"); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("destroy of an unknown one: %v", err)
	}
}

// Nobody calls it: the reaper alone finds out, and wakes the heartbeat.
func TestReaperFindsWhatEnded(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	n.reap(t.Context())
	select {
	case <-n.endedNow:
		t.Fatal("woken for nothing")
	default:
	}
	fail := true
	rt.onDestroy = func(context.Context, string) error {
		if fail {
			return errors.New("busy")
		}
		return nil
	}
	rt.end("sb1", outOfMemory)
	n.reap(t.Context())
	select {
	case <-n.endedNow:
	default:
		t.Error("the heartbeat was not woken")
	}
	if len(*n.held()) != 0 || n.gone("sb1") == nil {
		t.Errorf("held %v, gone %v", *n.held(), n.gone("sb1"))
	}
	fail = false
	for deadline := time.Now().Add(10 * time.Second); rt.isLive("sb1"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a destroy that failed is not tried again")
		}
		n.reap(t.Context())
	}
}

func TestDestroyOfASandboxThatEnded(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	rt.end("sb1", outOfMemory)
	if err := n.Destroy(t.Context(), "sb1"); err != nil || rt.isLive("sb1") {
		t.Fatalf("err %v, live %v", err, rt.isLive("sb1"))
	}
}

// The guest's connections close before the runtime knows why.
func TestRequestThatLosesItsGuest(t *testing.T) {
	for name, ends := range map[string]bool{"ended": true, "alive": false} {
		t.Run(name, func(t *testing.T) {
			n, rt := newHookNode(t, Config{})
			mustCreate(t, n, "sb1")
			var once atomic.Bool
			rt.dial = func(context.Context) (net.Conn, error) {
				if ends && once.CompareAndSwap(false, true) {
					time.AfterFunc(50*time.Millisecond, func() { rt.end("sb1", outOfMemory) })
				}
				return nil, errors.New("connection refused")
			}
			n.sbx["sb1"].guestRT.CloseIdleConnections() // the request has to dial
			rec := call(n, "GET", "sandboxes/sb1/guest/v1/status")
			if ends && (rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), outOfMemory)) {
				t.Errorf("%d %s, want 410 with the reason", rec.Code, rec.Body)
			}
			if !ends && (rec.Code != http.StatusBadGateway || n.gone("sb1") != nil) {
				t.Errorf("%d %s, want 502", rec.Code, rec.Body)
			}
		})
	}
}

// A paused sandbox with a complete snapshot comes back from it.
func TestHibernatedSandboxDidNotEnd(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	rt.onDestroy = func(context.Context, string) error { return errors.New("busy") }
	n.reap(t.Context()) // the snapshot is there, its processes still are too
	rt.end("sb1", outOfMemory)
	n.reap(t.Context())
	if e := n.sbx["sb1"]; e == nil || e.manifest == nil {
		t.Fatal("the sandbox has no snapshot")
	}
	if err := n.gone("sb1"); err != nil {
		t.Error(err)
	}
	if !slices.Equal(*n.held(), []string{"sb1"}) {
		t.Errorf("held = %v", n.held())
	}
}

func TestEndedSandboxesAreForgotten(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	now := time.Now()
	n.mu.Lock()
	n.rememberEnded("old", "x", now.Add(-endedRetention-time.Minute))
	n.rememberEnded("first", "x", now.Add(-time.Hour))
	for i := range maxEnded {
		n.rememberEnded(fmt.Sprint("sb", i), "x", now)
	}
	size := len(n.ended)
	n.mu.Unlock()
	if size != maxEnded || n.gone("old") != nil || n.gone("first") != nil || n.gone("sb0") == nil {
		t.Errorf("%d kept, old %v, first %v, sb0 %v", size, n.gone("old"), n.gone("first"), n.gone("sb0"))
	}
}

func TestEndedSince(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	now := time.Now()
	n.mu.Lock()
	n.rememberEnded("before", "x", now.Add(-time.Second))
	n.rememberEnded("after", "out of memory", now.Add(time.Second))
	n.mu.Unlock()
	if got := n.EndedSince(now); len(got) != 1 || got["after"] != "out of memory" {
		t.Errorf("%v", got)
	}
}

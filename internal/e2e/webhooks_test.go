package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The whole life of a sandbox reaches a webhook in order, also what its node
// did by itself.
func TestWebhookLifecycle(t *testing.T) {
	var mu sync.Mutex
	var got []proto.Event
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var ev proto.Event
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Errorf("%s: %v", b, err)
		}
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
	}))
	defer hook.Close()
	seen := func(id string) (out []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range got {
			if ev.Data.SandboxID == id {
				out = append(out, ev.Type+" "+ev.Data.Reason)
			}
		}
		return out
	}
	wait := func(id string, want ...string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if l := seen(id); slices.Equal(l, want) {
				return
			} else if time.Now().After(end) {
				t.Fatalf("events of %s: %q, want %q", id, l, want)
			}
		}
	}

	c := startSlowWake(t, 700*time.Millisecond, 500*time.Millisecond)
	if code := c.do("POST", "/v1/webhooks", proto.CreateWebhookRequest{URL: hook.URL}, nil); code != http.StatusCreated {
		t.Fatalf("webhook: %d", code)
	}
	var sb, fork proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Metadata: map[string]string{"task": "7"}}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	path := "/v1/sandboxes/" + sb.ID
	want := []string{"sandbox.created create", "sandbox.started create", "sandbox.paused idle", "sandbox.stopped idle"}
	wait(sb.ID, want...)
	if res, err := c.sandbox(sb.ID).Exec(context.Background(), proto.ExecRequest{Cmd: []string{"true"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("exec: %+v %v", res, err)
	}
	for _, op := range []string{"/pause", "/resume", "/pause"} {
		if code := c.do("POST", path+op, nil, nil); code != http.StatusOK {
			t.Fatalf("%s: %d", op, code)
		}
	}
	want = append(want, "sandbox.started ", "sandbox.paused user", "sandbox.started ", "sandbox.paused user", "sandbox.stopped user")
	wait(sb.ID, want...)
	if code := c.do("POST", path+"/fork", nil, &fork); code != http.StatusCreated {
		t.Fatalf("fork: %d", code)
	}
	if code := c.do("DELETE", path, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	wait(sb.ID, append(want, "sandbox.deleted user")...)
	if l := seen(fork.ID); len(l) < 2 || l[0] != "sandbox.created fork" || l[1] != "sandbox.started fork" {
		t.Errorf("events of the fork: %q", l)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range got {
		if ev.Data.Metadata["task"] != "7" || ev.Data.Template != "base" || ev.Data.State == "" || (ev.Data.ParentID == sb.ID) != (ev.Data.SandboxID == fork.ID) || time.Since(ev.Timestamp).Abs() > time.Minute {
			t.Errorf("event: %+v", ev)
		}
	}
}

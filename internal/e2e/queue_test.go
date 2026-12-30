package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox waits on two replicas for a place on a real node, and then does the
// work that it was made for.
func TestQueueForARealSandbox(t *testing.T) {
	h := startHA(t, haOpts{})
	one := 1
	if _, err := h.a.Store.(store.OwnerStore).SetOwner(h.ctx, "o1", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: &one}}); err != nil {
		t.Fatal(err)
	}
	first := createSandbox(t, h.apiA)
	var w proto.Sandbox
	if code := h.apiB.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{QueueSec: 60, Run: &proto.RunRequest{Shell: "echo done > $HOME/result"}}, &w); code != http.StatusCreated || w.State != "queued" || w.Queue == nil || w.Run != nil {
		t.Fatalf("%d %+v", code, w)
	}
	for _, a := range []*api{h.apiA, h.apiB} {
		if got, code := getSandbox(a, w.ID); code != 200 || got.State != "queued" {
			t.Errorf("%d %+v", code, got)
		}
		if _, err := a.sandbox(w.ID).Exec(h.ctx, proto.ExecRequest{Shell: "true"}); err == nil {
			t.Error("a command ran in a sandbox that waits")
		}
	}
	if code := h.apiA.do("DELETE", "/v1/sandboxes/"+first, nil, nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	waitFor(t, 15*time.Second, "its start", func() bool {
		got, code := getSandbox(h.apiB, w.ID)
		return code == 200 && got.State == proto.StateRunning && got.Run != nil
	})
	waitFor(t, 10*time.Second, "its command to end", func() bool {
		res, err := h.apiA.sandbox(w.ID).Exec(h.ctx, proto.ExecRequest{Shell: "cat $HOME/result"})
		return err == nil && res.Stdout == "done\n"
	})
}

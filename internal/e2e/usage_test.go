package e2e

import (
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// How long a sandbox ran, from its node to the store and out: it grows while the
// sandbox runs, stands still while it is paused, and is still there after it.
func TestUsageOfARealSandbox(t *testing.T) {
	a, c := start(t, app.Config{HeartbeatInterval: 20 * time.Millisecond})
	id := createSandbox(t, c)
	used := func() int64 {
		t.Helper()
		var sb proto.Sandbox
		if code := c.do("GET", "/v1/sandboxes/"+id, nil, &sb); code != 200 || sb.Usage == nil {
			t.Fatalf("%d %+v", code, sb)
		}
		return sb.Usage.ActiveMs
	}
	waitFor(t, 5*time.Second, "300 ms of use", func() bool { return used() >= 300 })
	made := time.Now()
	if code := c.do("POST", "/v1/sandboxes/"+id+"/pause", nil, nil); code != 200 {
		t.Fatal(code)
	}
	time.Sleep(100 * time.Millisecond) // the last heartbeats of when it ran
	paused := used()
	time.Sleep(200 * time.Millisecond)
	if now := used(); now != paused {
		t.Errorf("a paused sandbox goes on counting: %d, then %d ms", paused, now)
	}
	if code := c.do("DELETE", "/v1/sandboxes/"+id, nil, nil); code != 204 {
		t.Fatal(code)
	}
	hour := made.UTC().Truncate(time.Hour)
	l, err := a.Store.SumUsage(t.Context(), store.UsageQuery{From: hour.Add(-time.Hour), To: hour.Add(2 * time.Hour), BySandbox: true, Limit: 10})
	if err != nil || len(l) != 1 || l[0].SandboxID != id || l[0].ActiveMs != paused {
		t.Errorf("%+v %v", l, err)
	}
}

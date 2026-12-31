package gateway

import (
	"fmt"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) features(features ...string) {
	s.t.Helper()
	n, err := s.cfg.Store.GetNode(s.t.Context(), "n1")
	if err != nil {
		s.t.Fatal(err)
	}
	n.Features = storedFeatures(features)
	if err := s.cfg.Store.UpsertNode(s.t.Context(), n); err != nil {
		s.t.Fatal(err)
	}
}

const freeLimits = `{"limits":{"idle_pause":{"min_sec":600,"max_sec":1800,"can_disable":false},"max_run":{"start_sec":7200,"most_sec":28800}}}`

func TestTimesOfAnOwnerAreChecked(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	for _, l := range []string{
		`"idle_pause":{}`, `"idle_pause":{"min_sec":60}`, `"idle_pause":{"min_sec":60,"max_sec":59}`, `"idle_pause":{"min_sec":-1,"max_sec":60}`, `"idle_pause":{"max_sec":999999999}`,
		`"idle_pause":{"max_sec":60,"other":1}`, `"max_run":{}`, `"max_run":{"start_sec":60}`, `"max_run":{"start_sec":60,"most_sec":59}`, `"max_run":{"start_sec":0,"most_sec":59}`,
	} {
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", `{"limits":{`+l+`}}`)
	}
	for _, l := range []string{`"idle_pause":{"max_sec":60}`, `"idle_pause":{"min_sec":60,"can_disable":true}`, `"max_run":{"start_sec":1,"most_sec":1}`} {
		s.setOwner("a", `{"limits":{`+l+`}}`)
	}
	o := s.setOwner("a", freeLimits)
	me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", ""))
	for _, l := range []proto.OwnerLimits{o.Limits, me.Owner.Limits} {
		if *l.IdlePause != (proto.IdlePause{MinSec: 600, MaxSec: 1800}) || *l.MaxRun != (proto.MaxRun{StartSec: 7200, MostSec: 28800}) {
			t.Errorf("%+v %+v", l.IdlePause, l.MaxRun)
		}
	}
}

// Who may ask for what, when a sandbox is made and later.
func TestAskingForAnIdlePause(t *testing.T) {
	s, n := guardServer(t, store.NewMemory(), nil)
	limits := map[string]string{
		"bound": freeLimits,
		"fixed": `{"limits":{"idle_pause":{"min_sec":1800,"max_sec":1800}}}`,
		"off":   `{"limits":{"idle_pause":{"min_sec":600,"can_disable":true}}}`,
	}
	s.addKey("k", &proto.KeyPolicy{IdlePauseSec: 60}, "")
	s.addKey("d", &proto.KeyPolicy{IdleDeleteSec: 3600}, "")
	for _, c := range []struct {
		key   string // or the limits, for the key a
		ask   int
		shown int // 0: not there
		code  int
		limit string
	}{
		{"a", 0, 0, 0, ""}, {"a", 60, 60, 0, ""}, {"a", -1, -1, 0, ""}, {"a", -2, 0, 400, ""}, {"a", maxTimeoutSec + 1, 0, 400, ""},
		{"bound", 0, 0, 0, ""}, {"bound", 600, 600, 0, ""}, {"bound", 1800, 1800, 0, ""},
		{"bound", 599, 0, 403, "idle_pause_min_sec"}, {"bound", 1801, 0, 403, "idle_pause_max_sec"}, {"bound", -1, 0, 403, "idle_pause_max_sec"},
		{"fixed", 0, 1800, 0, ""}, {"fixed", 1800, 1800, 0, ""},
		{"off", -1, -1, 0, ""}, {"off", 90000, 90000, 0, ""}, {"off", 60, 0, 403, "idle_pause_min_sec"},
		{"k", 0, 60, 0, ""}, {"k", 30, 30, 0, ""}, {"k", 61, 0, 403, ""}, {"k", -1, 0, 403, ""},
		{"d", 0, 0, 0, ""}, {"d", 3600, 3600, 0, ""}, {"d", 3601, 0, 400, ""}, {"d", -1, 0, 400, ""},
	} {
		if l := limits[c.key]; l != "" {
			s.setOwner("a", l)
			c.key = "a"
		} else {
			s.setOwner("a", `{"limits":{}}`)
		}
		body, there := fmt.Sprintf(`{"idle_pause_sec":%d}`, c.ask), s.make(c.key, `{}`)
		if c.code != 0 {
			for _, to := range [][2]string{{"POST", "/v1/sandboxes"}, {"PATCH", "/v1/sandboxes/" + there}} {
				code := codeOf(c.code)
				if c.limit != "" {
					code = proto.CodeLimitExceeded
				}
				e := s.refused(c.code, code, c.key, to[0], to[1], body)
				if c.limit != "" && (e.Limit == nil || e.Limit.Name != c.limit || e.Limit.Asked != int64(c.ask)) {
					t.Errorf("%s %s of %s: %+v", to[0], body, c.key, e.Limit)
				}
			}
			continue
		}
		made := s.make(c.key, body)
		if got := s.sandbox(c.key, made).IdlePauseSec; got != c.shown {
			t.Errorf("%s made with %d has %d, want %d", c.key, c.ask, got, c.shown)
		}
		if got := s.patched(c.key, there, body).IdlePauseSec; got != c.shown {
			t.Errorf("%s changed to %d has %d, want %d", c.key, c.ask, got, c.shown)
		}
		if g := n.guard(there); g.IdlePauseSec == nil || *g.IdlePauseSec != c.ask && !(c.key == "k" && c.ask == 0) {
			t.Errorf("the node was told %+v for %d of %s", g.IdlePauseSec, c.ask, c.key)
		}
	}

	// What was asked for holds again when the limits allow it.
	s.setOwner("a", `{"limits":{}}`)
	id := s.make("a", `{"idle_pause_sec":-1}`)
	s.setOwner("a", freeLimits)
	if got := s.sandbox("a", id).IdlePauseSec; got != 1800 {
		t.Errorf("within the limits: %d", got)
	}
	until(t, "the node told", func() bool { g := n.guard(id); return g.IdlePause != nil && g.MaxRun != nil && *g.IdlePauseSec == -1 })
	s.setOwner("a", `{"limits":{}}`)
	if got := s.sandbox("a", id).IdlePauseSec; got != -1 {
		t.Errorf("without them: %d", got)
	}
	until(t, "the node told that they are gone", func() bool { g := n.guard(id); return g.IdlePause == nil && g.MaxRun == nil })
	s.want(200, "a", "PATCH", "/v1/sandboxes/"+id, `{"name":"both","idle_pause_sec":5}`)
	if sb := s.sandbox("a", id); sb.Name != "both" || sb.IdlePauseSec != 5 {
		t.Errorf("%+v", sb)
	}
	for _, body := range []string{`{"name":"half","idle_pause_sec":-2}`, `{"name":"  ","idle_pause_sec":9}`} {
		s.refused(400, "invalid_request", "a", "PATCH", "/v1/sandboxes/"+id, body)
	}
	if sb := s.sandbox("a", id); sb.Name != "both" || sb.IdlePauseSec != 5 {
		t.Errorf("a part of what was refused holds: %+v", sb)
	}
}

// Nodes from before can't be told: they get no new sandbox that depends on it,
// and learn the rest once they are upgraded.
func TestTimesOnAnOlderNode(t *testing.T) {
	s, n := guardServer(t, store.NewMemory(), nil)
	id := s.make("a", `{}`)
	s.features(proto.NodeFeatureSuspend, proto.NodeFeatureGuard)
	s.refused(409, proto.CodeNodeTooOld, "a", "PATCH", "/v1/sandboxes/"+id, `{"idle_pause_sec":60}`)
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{"idle_pause_sec":-1}`)
	s.make("a", `{"idle_pause_sec":60}`) // as with a key

	s.setOwner("a", freeLimits)
	for _, c := range [][2]string{{"/v1/sandboxes", `{}`}, {"/v1/sandboxes/" + id + "/fork", ``}, {"/v1/sandboxes/" + id + "/fork", `{"count":2}`}} {
		s.refused(409, proto.CodeNodeTooOld, "a", "POST", c[0], c[1])
	}
	s.make("b", `{}`)
	s.setOwner("a", `{"limits":{"max_run":{"start_sec":60,"most_sec":60}},"starts_blocked":{"code":"c","message":"m"}}`)
	s.want(200, "a", "POST", "/v1/sandboxes/"+id+"/exec", `{"shell":"true"}`)
	if n.guard(id).NoStart == nil {
		t.Error("it is not told what it can know")
	}
	if l, err := s.cfg.Store.ListGuardDue(t.Context()); err != nil || len(l) != 2 {
		t.Errorf("%d are due (%v), want both", len(l), err)
	}
	s.features(proto.NodeFeatures...)
	until(t, "the node told after its upgrade", func() bool {
		l, err := s.cfg.Store.ListGuardDue(t.Context())
		return err == nil && len(l) == 0 && n.guard(id).MaxRun != nil
	})
}

// The end of a run is what the node says, and the reason of its command goes on
// record.
func TestMaxRunIsShown(t *testing.T) {
	end := time.Now().Add(time.Hour).UTC()
	sec := 1800
	c := caller{}
	sb := withNode(c, store.Sandbox{ID: "x"}, proto.NodeSandbox{RunEndsAt: &end, IdlePauseSec: &sec})
	if sb.RunEndsAt == nil || !sb.RunEndsAt.Equal(end) || sb.IdlePauseSec != sec {
		t.Errorf("%+v", sb)
	}

	s, _ := guardServer(t, store.NewMemory(), nil)
	id := s.make("a", `{}`)
	run := encodeRun(proto.SandboxRun{State: proto.RunRunning, PID: 7, StartedAt: time.Now()})
	if err := s.cfg.Store.SetSandboxRun(t.Context(), id, store.RunChange{To: run}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.cfg.Store.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.lockedRunEnded(t.Context(), rec, proto.SandboxRun{State: proto.RunInterrupted, Error: "too long", Reason: proto.RunMaxRun}); err != nil {
		t.Fatal(err)
	}
	if r := s.sandbox("a", id).Run; r == nil || r.State != proto.RunInterrupted || r.Reason != proto.RunMaxRun || r.Error != "too long" {
		t.Errorf("%+v", r)
	}
}

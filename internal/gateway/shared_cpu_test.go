package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) toldBy(token string, evs ...proto.NodeEvent) int {
	s.t.Helper()
	b, err := json.Marshal(proto.NodeEvents{Events: evs})
	if err != nil {
		s.t.Fatal(err)
	}
	return s.nodeCall("POST", "n1/events", token, string(b), "").Code
}

var events int

func usedTooMuch(id string, at time.Time) proto.NodeEvent {
	events++
	l := &proto.CPULimit{VCPUs: 1, Reason: proto.CPUConstantUse, Since: at, Until: at.Add(24 * time.Hour)}
	return proto.NodeEvent{ID: fmt.Sprintf("evt_cpu%d", events), SandboxID: id, Type: proto.EventSandboxCPULimited, Reason: l.Reason, At: at, CPULimit: l, ConstantUse: true}
}

// What a node finds out about one sandbox reaches all of its owner, new ones too,
// and stays when the sandbox is gone.
func TestConstantUseHoldsForTheOwner(t *testing.T) {
	memoryAndSQLite(t, func(t *testing.T, open func() store.Store) {
		s, n := guardServer(t, open(), nil)
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", `{"limits":{"cpu":"mine"}}`)
		s.setOwner("a", `{"limits":{"cpu":"shared"}}`)
		s.setOwner("b", `{"limits":{"cpu":"shared"}}`)
		hot, other, not := s.make("a", `{}`), s.make("a", `{}`), s.make("b", `{}`)
		until(t, "the node told", func() bool { return n.guard(other).CPU != nil && n.guard(not).CPU != nil })
		limited := func(id string) bool { g := n.guard(id).CPU; return g != nil && g.Limited != nil }

		at := time.Now().Add(-time.Second).UTC()
		busy := usedTooMuch(not, at) // only one of the two is about the owner
		busy.ConstantUse = false
		if code := s.toldBy("tok", busy, usedTooMuch(hot, at)); code != http.StatusNoContent {
			t.Fatal(code)
		}
		until(t, "the others limited", func() bool { return limited(hot) && limited(other) })
		o := admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", "")
		me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", "")).Owner
		for _, l := range []*proto.CPULimited{o.CPULimited, me.CPULimited} {
			if l == nil || !l.Since.Equal(at) || !l.Until.Equal(at.Add(24*time.Hour)) {
				t.Errorf("%+v", l)
			}
		}
		if limited(not) || admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/b", "").CPULimited != nil {
			t.Error("another owner is limited")
		}
		s.want(204, "a", "DELETE", "/v1/sandboxes/"+hot, "")
		id := s.make("a", `{}`)
		until(t, "a new one limited", func() bool { return limited(id) })

		if o = admIn[proto.Owner](s, 200, "DELETE", "/admin/v1/owners/a/cpu-limit", ""); o.CPULimited != nil {
			t.Errorf("%+v", o.CPULimited)
		}
		until(t, "all of them have theirs again", func() bool { return !limited(id) && !limited(other) && n.guard(id).CPU.Lifted != nil })
		if code := s.toldBy("tok", usedTooMuch(other, at)); code != http.StatusNoContent { // it was on its way
			t.Fatal(code)
		}
		if o = admIn[proto.Owner](s, 200, "DELETE", "/admin/v1/owners/a/cpu-limit", ""); o.CPULimited != nil {
			t.Errorf("what was before counts: %+v", o.CPULimited)
		}
		s.admCode(404, "not_found", "DELETE", "/admin/v1/owners/nobody/cpu-limit", "")

		s.toldBy("tok", usedTooMuch(other, time.Now()))
		until(t, "it is limited again", func() bool { return limited(id) })
		s.setOwner("a", `{"limits":{}}`)
		until(t, "nothing is shared", func() bool { return n.guard(id).CPU == nil && n.guard(other).CPU == nil })
	})
}

// A node can't decide about sandboxes that it doesn't have, nor for how long it
// likes.
func TestWhatANodeSaysOfCPUs(t *testing.T) {
	s, _ := guardServer(t, store.NewMemory(), nil)
	s.setOwner("a", `{"limits":{"cpu":"shared"}}`)
	id := s.make("a", `{}`)
	limit := func() *proto.CPULimited {
		return admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", "").CPULimited
	}
	if code := s.toldBy("other", usedTooMuch(id, time.Now())); code != http.StatusNotFound {
		t.Error(code)
	}
	sb, err := s.cfg.Store.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	sb.NodeID = "n2"
	if err := s.cfg.Store.UpdateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	s.toldBy("tok", usedTooMuch(id, time.Now()), usedTooMuch("nobody", time.Now()))
	if l := limit(); l != nil {
		t.Fatalf("%+v", l)
	}
	sb.NodeID = "n1"
	if err := s.cfg.Store.UpdateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	odd := usedTooMuch(id, time.Now())
	odd.CPULimit.Reason = "because"
	none, back := usedTooMuch(id, time.Now()), usedTooMuch(id, time.Now())
	none.CPULimit, back.CPULimit.Until = nil, back.At.Add(-time.Hour)
	s.toldBy("tok", odd, none, back)
	if l := limit(); l != nil {
		t.Fatalf("%+v", l)
	}
	ahead := usedTooMuch(id, time.Now().Add(1000*time.Hour))
	ahead.CPULimit.Until = ahead.At.Add(1000 * time.Hour)
	s.toldBy("tok", ahead)
	if l := limit(); l == nil || time.Until(l.Until) > proto.MaxCPULimited {
		t.Errorf("%+v", l)
	}
}

// Webhooks and the stream of the admin API get what holds, or has ended.
func TestCPUEvents(t *testing.T) {
	s := toldServer(t, store.NewMemory())
	if err := s.cfg.Store.CreateSandbox(t.Context(), store.Sandbox{ID: "sb1", OwnerID: "a", TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateRunning}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	l := &proto.CPULimit{VCPUs: 1.5, Reason: proto.CPUBusyServer, Since: at, Until: at.Add(time.Hour)}
	s.nodeTells(204, proto.NodeEvent{ID: "evt_1", SandboxID: "sb1", Type: proto.EventSandboxCPULimited, Reason: l.Reason, At: at, CPULimit: l},
		proto.NodeEvent{ID: "evt_2", SandboxID: "sb1", Type: proto.EventSandboxCPURestored, Reason: l.Reason, At: at, CPULimit: l},
		proto.NodeEvent{ID: "evt_3", SandboxID: "sb1", Type: proto.EventSandboxPaused, Reason: "idle", At: at, CPULimit: l})
	page, err := s.cfg.Store.ListEvents(t.Context(), store.EventQuery{After: -1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range page.Events {
		var d proto.EventData
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatal(err)
		}
		has := "-"
		if d.CPULimit != nil {
			has = fmt.Sprint(d.CPULimit.VCPUs)
		}
		got = append(got, ev.Type+" "+has+" "+ev.State)
	}
	if want := []string{"sandbox.cpu_limited 1.5 ", "sandbox.cpu_restored 1.5 ", "sandbox.paused - paused"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	sb := withNode(caller{}, store.Sandbox{ID: "x"}, proto.NodeSandbox{CPULimit: l})
	if sb.CPULimit == nil || *sb.CPULimit != *l {
		t.Errorf("%+v", sb.CPULimit)
	}
}

// Who shares CPUs gets no sandbox where nobody sees to it.
func TestSharedCPUsOnAnOlderNode(t *testing.T) {
	s, _ := guardServer(t, store.NewMemory(), nil)
	s.setOwner("a", `{"limits":{"cpu":"shared"}}`)
	s.features(proto.NodeFeatureSuspend, proto.NodeFeatureGuard, proto.NodeFeatureGuardTimes)
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{}`)
	s.make("b", `{}`)
	s.features(proto.NodeFeatures...)
	s.make("a", `{}`)
}

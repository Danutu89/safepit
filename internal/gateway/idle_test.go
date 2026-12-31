package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) sandbox(key, id string) proto.Sandbox {
	s.t.Helper()
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, key, "GET", "/v1/sandboxes/"+id, "")), &sb); err != nil {
		s.t.Fatal(err)
	}
	return sb
}

func (s *testServer) fork(key, id string) proto.Sandbox {
	s.t.Helper()
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, key, "POST", "/v1/sandboxes/"+id+"/fork", `{}`)), &sb); err != nil {
		s.t.Fatal(err)
	}
	return sb
}

func TestTimeoutWithinKeyPolicy(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addKey("k", &proto.KeyPolicy{MaxTTLSec: 3600}, "")
	s.addKey("free", &proto.KeyPolicy{}, "")

	// lasts is for how long from now a sandbox is there; 0 = for ever.
	lasts := func(sb proto.Sandbox) time.Duration {
		if sb.ExpiresAt == nil {
			return 0
		}
		return time.Until(*sb.ExpiresAt).Round(10 * time.Minute)
	}
	byDefault, asked := s.make("k", `{}`), s.make("k", `{"timeout_sec":1200}`)
	for id, want := range map[string]time.Duration{
		byDefault:                           time.Hour,
		asked:                               20 * time.Minute,
		s.make("k", `{"timeout_sec":3600}`): time.Hour,
		s.make("free", `{}`):                0,
	} {
		if got := lasts(s.sandbox("a", id)); got != want {
			t.Errorf("%s lasts %s, want %s", id, got, want)
		}
	}
	created := node.created
	s.want(http.StatusForbidden, "k", "POST", "/v1/sandboxes", `{"timeout_sec":3601}`)
	if node.created != created {
		t.Error("the node was asked to start a refused sandbox")
	}

	// A copy lives as long as its source, and no longer than the key allows.
	if got := lasts(s.fork("k", asked)); got != 20*time.Minute {
		t.Errorf("a fork lasts %s, its source 20m", got)
	}
	ctx := t.Context()
	if err := s.cfg.Store.SetSandboxExpiry(ctx, asked, nil); err != nil {
		t.Fatal(err)
	}
	if got := lasts(s.fork("k", asked)); got != time.Hour {
		t.Errorf("a fork of one that never expires lasts %s, the key allows 1h", got)
	}
	if got := lasts(s.fork("a", asked)); got != 0 {
		t.Errorf("an admin's fork lasts %s, want no end", got)
	}
}

func TestIdleLimitsOfAKey(t *testing.T) {
	st := store.NewMemory()
	s, node := policyServer(t, st, nil)
	old, now := proto.IdleLimits{IdlePauseSec: 60, IdleDeleteSec: 3600}, proto.IdleLimits{IdlePauseSec: 30}
	s.addKey("k", &proto.KeyPolicy{IdlePauseSec: 60, IdleDeleteSec: 3600}, "")
	check := func(id string, want proto.IdleLimits) {
		t.Helper()
		if got := s.sandbox("a", id).IdleLimits; got != want {
			t.Errorf("shown %+v, want %+v", got, want)
		}
		if got := node.idle[id]; got != want {
			t.Errorf("the node got %+v, want %+v", got, want)
		}
	}
	check(s.make("a", `{}`), proto.IdleLimits{})
	id := s.make("k", `{}`)
	check(id, old)

	// A changed policy is for what is made from now on.
	policy, err := EncodeKeyPolicy(&proto.KeyPolicy{IdlePauseSec: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAPIKeyPolicy(t.Context(), "keyk", policy); err != nil {
		t.Fatal(err)
	}
	check(id, old)
	check(s.make("k", `{}`), now)
	check(s.fork("k", id).ID, now)
	check(s.fork("a", id).ID, old) // no limits of its own: the source's
}

func TestReapIdle(t *testing.T) {
	const bytes = 7
	hour := func(state string) proto.NodeSandbox {
		return proto.NodeSandbox{State: state, LastActive: time.Now().Add(-time.Hour), EgressBytesIn: bytes}
	}
	recent := hour(proto.StatePaused)
	recent.LastActive = time.Now()
	for name, c := range map[string]struct {
		held  proto.NodeSandbox
		limit int // idle_delete_sec
		node  int // its answer to expire-idle
		asked bool
		gone  bool
	}{
		"paused":            {held: hour(proto.StatePaused), limit: 1800, asked: true, gone: true},
		"hibernated":        {held: hour(proto.StateHibernated), limit: 1800, asked: true, gone: true},
		"running":           {held: hour(proto.StateRunning), limit: 1800},
		"not for long":      {held: recent, limit: 1800},
		"no limit":          {held: hour(proto.StatePaused)},
		"called meanwhile":  {held: hour(proto.StatePaused), limit: 1800, node: http.StatusConflict, asked: true},
		"older node":        {held: hour(proto.StatePaused), limit: 1800, node: http.StatusNotFound, asked: true},
		"failed on node":    {held: hour(proto.StatePaused), limit: 1800, node: http.StatusInternalServerError, asked: true},
		"not on its node":   {limit: 1800},
		"in a state of new": {held: hour("melting"), limit: 1800},
	} {
		t.Run(name, func(t *testing.T) {
			st := store.NewMemory()
			s, node := policyServer(t, st, func(c *Config) { c.ReaperInterval = -1 })
			s.addKey("k", &proto.KeyPolicy{IdleDeleteSec: c.limit}, "")
			id := s.make("k", `{}`)
			if c.held.State != "" {
				c.held.ID = id
				node.held = []proto.NodeSandbox{c.held}
			}
			node.expire = c.node
			s.reapExpired(time.Now())

			var asked []string
			if c.asked {
				asked = []string{id + " 1800"}
			}
			if !slices.Equal(node.expired, asked) {
				t.Errorf("the node was asked %q, want %q", node.expired, asked)
			}
			_, err := st.GetSandbox(t.Context(), id)
			if gone := errors.Is(err, store.ErrNotFound); gone != c.gone {
				t.Errorf("record gone: %v (%v), want %v", gone, err, c.gone)
			}
			if got := slices.Contains(s.usageKinds(id), "egress_bytes"); got != c.gone {
				t.Errorf("usage %v", s.usageKinds(id))
			}
		})
	}
}

// Without its node nobody knows how long a sandbox has been idle.
func TestReapIdleWithoutTheNode(t *testing.T) {
	st := store.NewMemory()
	s, node := policyServer(t, st, func(c *Config) { c.ReaperInterval = -1 })
	s.addKey("k", &proto.KeyPolicy{IdleDeleteSec: 60}, "")
	id := s.make("k", `{}`)
	node.held = []proto.NodeSandbox{{ID: id, State: proto.StatePaused, LastActive: time.Now().Add(-time.Hour)}}
	nc, _ := s.nodes.get("n1")
	s.nodes.removeIfSame("n1", nc)
	s.reapExpired(time.Now())
	if _, err := st.GetSandbox(t.Context(), id); err != nil || len(node.expired) != 0 {
		t.Fatalf("record: %v; asked: %v", err, node.expired)
	}
	s.nodes.put(nc)
	s.reapExpired(time.Now())
	if _, err := st.GetSandbox(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("record after the node came back: %v", err)
	}
}

// The states in which the reaper deletes idle sandboxes are named: one of a
// newer version is left alone, whatever its node says.
func TestIdleReaperKnowsItsStates(t *testing.T) {
	for state, goes := range map[string]bool{
		proto.StateRunning: true, proto.StatePaused: true, proto.StateHibernated: true, proto.StateError: true,
		proto.StateCreating: false, proto.StateLost: false, "migrating": false,
	} {
		st := store.NewMemory()
		s, node := policyServer(t, st, func(c *Config) { c.ReaperInterval = -1 })
		s.addKey("k", &proto.KeyPolicy{IdleDeleteSec: 60}, "")
		id := s.make("k", `{}`)
		sb, err := st.GetSandbox(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		sb.State = state
		if err := st.UpdateSandbox(t.Context(), sb); err != nil {
			t.Fatal(err)
		}
		node.held = []proto.NodeSandbox{{ID: id, State: proto.StatePaused, LastActive: time.Now().Add(-time.Hour)}}
		s.reapExpired(time.Now())
		_, err = st.GetSandbox(t.Context(), id)
		if gone := errors.Is(err, store.ErrNotFound); gone != goes || len(node.expired) > 0 != goes {
			t.Errorf("%s: gone %v, node asked %q; want %v", state, gone, node.expired, goes)
		}
	}
}

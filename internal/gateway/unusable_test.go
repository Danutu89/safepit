package gateway

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox that its node has but can't use shows that, with the reason. It is
// neither lost nor reaped for it, and is as before once the node can use it.
func TestSandboxThatItsNodeCanNotUse(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, func(c *Config) { c.ReaperInterval = -1 })
	const why = "its record was written by Safepit 9.9.9 and needs deny_domains"
	ns := proto.NodeSandbox{ID: "sb1", State: proto.StateError, StateReason: why + "\n", LastActive: time.Now().Add(-24 * time.Hour)}
	var deleted []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/held", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, proto.HeldSandboxes{SandboxIDs: &[]string{"sb1"}, States: map[string]string{"sb1": ns.State}})
	})
	mux.HandleFunc("GET /internal/v1/sandboxes", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, []proto.NodeSandbox{ns})
	})
	mux.HandleFunc("GET /internal/v1/sandboxes/sb1", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, ns) })
	mux.HandleFunc("DELETE /internal/v1/sandboxes/sb1", func(w http.ResponseWriter, _ *http.Request) {
		deleted = append(deleted, "sb1")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/sb1/pause", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusConflict, proto.Error{Error: "sandbox sb1 can't be used: " + why})
	})
	s.addNode(mux)
	s.addSandbox("sb1", "a")

	if got := s.sandbox("a", "sb1"); got.State != proto.StateError || got.StateReason != why {
		t.Fatalf("the owner sees %q, %q", got.State, got.StateReason)
	}
	if body := s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes/sb1/pause", ""); !strings.Contains(body, why) {
		t.Errorf("a call to it answers %s", body)
	}
	for range 2 {
		if err := s.checkHeld(t.Context(), "n1", []string{"sb1"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.checkHeld(t.Context(), "n1", nil, nil); err != nil {
			t.Fatal(err)
		}
		s.reapExpired(time.Now().Add(lostRetention * 2))
	}
	if len(deleted) != 0 {
		t.Fatal("the reaper deleted it")
	}
	if got := s.stateOf("sb1"); got != proto.StateRunning {
		t.Errorf("its record says %q: once it is back, events, a new timeout and the check for lost ones need the state from before", got)
	}

	ns.State, ns.StateReason = proto.StatePaused, ""
	if got := s.sandbox("a", "sb1"); got.State != proto.StatePaused || got.StateReason != "" {
		t.Errorf("back on its node: %q, %q", got.State, got.StateReason)
	}
	ns.State, ns.StateReason = proto.StateError, why
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/sb1", "")
	if !slices.Equal(deleted, []string{"sb1"}) {
		t.Errorf("the node was asked to delete %q", deleted)
	}
	if _, err := st.GetSandbox(t.Context(), "sb1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the record after a delete: %v", err)
	}
}

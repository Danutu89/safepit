package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestRestartPolicyGoesToTheNode(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	restarts, at := 3, time.Now().UTC()
	policy, state, body := "", proto.StateRunning, ""
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			var req proto.NodeCreateRequest
			json.NewDecoder(r.Body).Decode(&req)
			policy = req.RestartPolicy
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/restart-policy"):
			var req proto.NodeRestartPolicy
			json.NewDecoder(r.Body).Decode(&req)
			policy, body = req.RestartPolicy, r.URL.Path
		}
		ns := proto.NodeSandbox{ID: "x", State: state, Runtime: "firecracker"}
		if policy == proto.RestartAlways {
			ns.RestartStatus = proto.RestartStatus{RestartPolicy: policy, Restarts: &restarts, RestartReason: "its server started again", RestartedAt: &at}
		}
		writeJSON(w, http.StatusOK, ns)
	}))
	const always = `{"restart_policy":"always"}`
	if text := s.want(http.StatusNotImplemented, "a", "POST", "/v1/sandboxes", always); !strings.Contains(text, `"code":"not_supported"`) {
		t.Errorf("%s", text)
	}
	s.addSandbox("sb1", "a")
	if text := s.want(http.StatusNotImplemented, "a", "PATCH", "/v1/sandboxes/sb1", always); !strings.Contains(text, `"code":"not_supported"`) {
		t.Errorf("%s", text)
	}
	s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/sb1", `{"restart_policy":"no"}`) // it has none

	row, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	row.Features = storedFeatures(proto.NodeFeatures)
	if err := st.UpsertNode(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	var sb proto.Sandbox
	decode := func(text string) proto.Sandbox {
		t.Helper()
		sb = proto.Sandbox{}
		if err := json.Unmarshal([]byte(text), &sb); err != nil {
			t.Fatal(err)
		}
		return sb
	}
	decode(s.want(http.StatusCreated, "a", "POST", "/v1/sandboxes", always))
	if policy != "always" || sb.RestartPolicy != "always" || sb.Restarts == nil || *sb.Restarts != 0 {
		t.Errorf("the node got %q, the client %+v", policy, sb.RestartStatus)
	}
	policy = ""
	decode(s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/sb1", always))
	if body != "/internal/v1/sandboxes/sb1/restart-policy" || policy != "always" || *sb.Restarts != 3 || sb.RestartReason == "" {
		t.Errorf("%s %q %+v", body, policy, sb.RestartStatus)
	}
	state = proto.StateRestarting
	if decode(s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/sb1", "")); sb.State != "restarting" || sb.RestartedAt == nil {
		t.Errorf("%+v", sb)
	}
	// If its node loses it now, it is lost like any other.
	if rec, _ := st.GetSandbox(t.Context(), "sb1"); !canBeLost(rec) {
		t.Errorf("%+v", rec)
	}
	if ok, err := st.MarkSandboxLost(t.Context(), "sb1", "why"); err != nil || !ok {
		t.Error(ok, err)
	}

	s.addSandbox("sb2", "a")
	for body, says := range map[string]string{
		`{"restart_policy":"sometimes"}`:         "must be",
		`{"restart_policy":""}`:                  "must be",
		`{"restart_policy":"always","name":"x"}`: "of its own",
		`{"restart_policy":"always","vcpus":2}`:  "of its own",
		`{"restart_policy":true}`:                "restart_policy",
		`{"restart":"always"}`:                   "restart",
	} {
		if text := s.want(http.StatusBadRequest, "a", "PATCH", "/v1/sandboxes/sb2", body); !strings.Contains(text, says) {
			t.Errorf("%s: %s", body, text)
		}
	}
	for _, body := range []string{`{"restart_policy":"on"}`, `{"restart_policy":"always","run":{"shell":"job"}}`} {
		s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", body)
	}
}

// A key whose sandboxes must not stay when nobody uses them can't get around
// that.
func TestRestartPolicyAndIdleLimits(t *testing.T) {
	limited := caller{policy: &proto.KeyPolicy{IdleDeleteSec: 60}}
	free := caller{policy: &proto.KeyPolicy{MaxTTLSec: 60}}
	if limited.mayRestart("always", proto.IdleLimits{}) == nil || free.mayRestart("always", proto.IdleLimits{IdlePauseSec: 1}) == nil {
		t.Error("it is awake for good")
	}
	if err := free.mayRestart("always", proto.IdleLimits{}); err != nil {
		t.Error(err)
	}
	if err := limited.mayRestart("no", proto.IdleLimits{IdlePauseSec: 1}); err != nil {
		t.Error(err)
	}
}

func TestRestartEvents(t *testing.T) {
	for _, typ := range []string{proto.EventSandboxRestarting, proto.EventSandboxRestarted} {
		state := stateAfter(typ)
		if state == "" || eventOf(state) == "" {
			t.Errorf("%s leaves it %q", typ, state)
		}
	}
}

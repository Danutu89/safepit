package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) stateOf(id string) string {
	s.t.Helper()
	sb, err := s.cfg.Store.GetSandbox(context.Background(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return sb.State
}

// heldNode answers GET /internal/v1/held with what answer returns.
func heldNode(answer func(w http.ResponseWriter)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/held", func(w http.ResponseWriter, r *http.Request) { answer(w) })
	return mux
}

func holds(ids ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		json.NewEncoder(w).Encode(map[string]any{"sandbox_ids": append([]string{}, ids...)})
	}
}

func (s *testServer) usageKinds(id string) []string {
	s.t.Helper()
	events, err := s.cfg.Store.ListUsage(context.Background(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

// Only sandboxes in a live state that the node itself, asked again, does not
// have are lost.
func TestCheckHeldMarksOnlyWhatTheNodeLacks(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.addNode(heldNode(holds("kept", "late", "asleep")))
	add := func(id, node, state string) {
		if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "a", TemplateID: "base", NodeID: node, State: state}); err != nil {
			t.Fatal(err)
		}
	}
	add("kept", "n1", proto.StateRunning)
	add("late", "n1", proto.StateRunning) // came to life after the report
	add("asleep", "n1", proto.StateHibernated)
	add("creating", "n1", proto.StateCreating)
	add("failed", "n1", proto.StateError)
	add("elsewhere", "n2", proto.StateRunning)
	add("gone", "n1", proto.StateRunning)
	add("gone-paused", "n1", proto.StatePaused)
	add("gone-asleep", "n1", proto.StateHibernated)
	if err := s.checkHeld(t.Context(), "n1", []string{"kept"}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"kept": proto.StateRunning, "late": proto.StateRunning, "asleep": proto.StateHibernated,
		"creating": proto.StateCreating, "failed": proto.StateError, "elsewhere": proto.StateRunning,
		"gone": proto.StateLost, "gone-paused": proto.StateLost, "gone-asleep": proto.StateLost,
	} {
		if got := s.stateOf(id); got != want {
			t.Errorf("%s is %q, want %q", id, got, want)
		}
	}
	if err := s.checkHeld(t.Context(), "n1", []string{"kept"}); err != nil {
		t.Fatal(err)
	}
	if got := s.usageKinds("gone"); !slices.Equal(got, []string{"lost"}) {
		t.Errorf("usage of a lost sandbox: %v, want one lost event", got)
	}
}

// The node may answer just before a create or fork finishes: that sandbox was
// not live when the check began, so it says nothing about it.
func TestCheckHeldIgnoresCreatesThatFinishMeanwhile(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(heldNode(func(w http.ResponseWriter) {
		s.addSandbox("new", "a")
		holds()(w)
	}))
	s.addSandbox("gone", "a")
	if err := s.checkHeld(t.Context(), "n1", nil); err != nil {
		t.Fatal(err)
	}
	if got := s.stateOf("new"); got != proto.StateRunning {
		t.Errorf("a sandbox created during the check is %q", got)
	}
	if got := s.stateOf("gone"); got != proto.StateLost {
		t.Errorf("the missing sandbox is %q", got)
	}
}

// Without a list from the node nothing is lost: absent is not empty.
func TestCheckHeldNeedsTheNodesAnswer(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter){
		"no endpoint": func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) },
		"error":       func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
		"no list":     func(w http.ResponseWriter) { fmt.Fprint(w, `{}`) },
		"cut short":   func(w http.ResponseWriter) { fmt.Fprint(w, `{"sandbox_ids":["other"`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, store.NewMemory(), nil)
			s.addNode(heldNode(answer))
			s.addSandbox("sb1", "a")
			if err := s.checkHeld(t.Context(), "n1", nil); err == nil {
				t.Error("no error, so the operator is not told")
			}
			if got := s.stateOf("sb1"); got != proto.StateRunning {
				t.Errorf("sandbox is %q", got)
			}
		})
	}
	t.Run("offline", func(t *testing.T) {
		s := newTestServer(t, store.NewMemory(), nil)
		s.addNode(heldNode(holds())).Close()
		s.addSandbox("sb1", "a")
		if err := s.checkHeld(t.Context(), "n1", nil); err == nil {
			t.Error("no error from a node that is gone")
		}
		if got := s.stateOf("sb1"); got != proto.StateRunning {
			t.Errorf("sandbox is %q", got)
		}
	})
}

// An older node's heartbeat has no list, and a broken body proves nothing.
func TestHeartbeatWithoutAListChecksNothing(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	var asked atomic.Int32
	s.addNode(heldNode(func(w http.ResponseWriter) {
		asked.Add(1)
		holds()(w)
	}))
	s.addSandbox("sb1", "a")
	beat := func(body string) {
		t.Helper()
		req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/n1/heartbeat", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+"node-token-1")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("heartbeat %q: %d %s", body, rec.Code, rec.Body)
		}
	}
	for _, body := range []string{``, `{}`, `{"sandbox_ids":null}`, `{"sandbox_ids":[]`, `{"sandbox_ids":["x",7]}`} {
		beat(body)
		s.heldMu.Lock()
		if s.heldChecks["n1"] {
			t.Errorf("heartbeat %q started a check", body)
		}
		s.heldMu.Unlock()
	}
	if n := asked.Load(); n != 0 || s.stateOf("sb1") != proto.StateRunning {
		t.Fatalf("node asked %d times, sandbox %q", n, s.stateOf("sb1"))
	}

	beat(`{"sandbox_ids":[]}`)
	for deadline := time.Now().Add(5 * time.Second); s.stateOf("sb1") != proto.StateLost; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("sandbox still %q after an empty report", s.stateOf("sb1"))
		}
	}
}

// A sandbox without a record is only logged, once: the node answers any
// request other than the list with a failure of this test.
func TestUnknownSandboxesAreOnlyLogged(t *testing.T) {
	log := &syncBuffer{}
	s := newTestServer(t, store.NewMemory(), func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(log, nil)) })
	mux := http.NewServeMux()
	mux.Handle("GET /internal/v1/held", heldNode(holds("orphan")))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { t.Errorf("the node got %s %s", r.Method, r.URL) })
	s.addNode(mux)
	for range 3 {
		// "deleted" is gone by the time the node is asked again.
		if err := s.checkHeld(t.Context(), "n1", []string{"orphan", "deleted"}); err != nil {
			t.Fatal(err)
		}
	}
	out := log.take()
	if n := strings.Count(out, "sandbox=orphan"); n != 1 || strings.Contains(out, "deleted") {
		t.Errorf("log:\n%s", out)
	}
}

// The record of a lost sandbox stays lostRetention, or until it expires, and
// goes without its node.
func TestReaperRemovesLostSandboxes(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	n := s.addNode(heldNode(holds()))
	s.addSandbox("sb1", "a")
	soon := time.Now().Add(time.Hour)
	if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: "sb2", OwnerID: "a", TemplateID: "base", NodeID: "n1", State: proto.StateRunning, ExpiresAt: &soon}); err != nil {
		t.Fatal(err)
	}
	if err := s.checkHeld(t.Context(), "n1", nil); err != nil {
		t.Fatal(err)
	}
	n.Close()
	left := func(after time.Duration) string {
		t.Helper()
		s.reapExpired(time.Now().Add(after))
		list, err := st.ListSandboxes(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, sb := range list {
			ids = append(ids, sb.ID)
		}
		slices.Sort(ids)
		return strings.Join(ids, " ")
	}
	for _, c := range []struct {
		after time.Duration
		want  string
	}{{time.Minute, "sb1 sb2"}, {lostRetention - time.Minute, "sb1"}, {lostRetention + time.Minute, ""}} {
		if got := left(c.after); got != c.want {
			t.Errorf("after %s: %q, want %q", c.after, got, c.want)
		}
	}
	if got := s.usageKinds("sb1"); len(got) != 2 || !slices.Contains(got, "lost") || !slices.Contains(got, "destroy") {
		t.Errorf("usage: %v", got)
	}
}

// A sandbox leaves its node before its record goes, and between the two the
// node may still be busy with its snapshots. A report that falls there, on any
// replica, finds a sandbox that is being deleted, not one that was lost.
func TestReportDuringDestroyIsNotALoss(t *testing.T) {
	for _, how := range []string{"destroy", "client gone", "reaper"} {
		for _, replicas := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s with %d gateways", how, replicas), func(t *testing.T) {
				st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				s := newTestServer(t, st, nil)
				checker := s
				if replicas == 2 {
					checker = newTestServer(t, st, nil)
				}
				ctx, leave := context.WithCancel(t.Context())
				defer leave()
				mux := http.NewServeMux()
				mux.Handle("GET /internal/v1/held", heldNode(holds()))
				mux.HandleFunc("GET /internal/v1/sandboxes/sb1", func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(proto.NodeSandbox{ID: "sb1", State: proto.StateRunning, EgressBytesIn: 1})
				})
				mux.HandleFunc("DELETE /internal/v1/sandboxes/sb1", func(w http.ResponseWriter, r *http.Request) {
					if err := checker.checkHeld(context.Background(), "n1", nil); err != nil {
						t.Error(err)
					}
					if how == "client gone" {
						leave()
						select { // a gateway that gives up with its client hangs up on the node
						case <-r.Context().Done():
						case <-time.After(50 * time.Millisecond):
						}
					}
					w.WriteHeader(http.StatusNoContent)
				})
				node := s.addNode(mux)
				if checker != s {
					checker.nodes.put(newNodeConn("n1", "node-token-1", node.URL))
				}
				s.addSandbox("sb1", "a")
				switch how {
				case "reaper":
					sb, err := st.GetSandbox(ctx, "sb1")
					if err != nil {
						t.Fatal(err)
					}
					past := time.Now().Add(-time.Minute)
					sb.ExpiresAt = &past
					if err := st.UpdateSandbox(ctx, sb); err != nil {
						t.Fatal(err)
					}
					s.reapExpired(time.Now())
				default:
					s.call(ctx, "a", "DELETE", "/v1/sandboxes/sb1", "")
				}
				if got := s.usageKinds("sb1"); !slices.Equal(got, []string{"destroy", "egress_bytes"}) {
					t.Errorf("usage is %v, want one destroy and its bytes", got)
				}
				if sb, err := st.GetSandbox(context.Background(), "sb1"); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("the record is still there: %+v %v", sb, err)
				}
			})
		}
	}
}

// A destroy that fails hides a loss only for a while: the sandbox may have
// been gone from the node all along.
func TestLossIsSeenAfterAFailedDestroy(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	mux := http.NewServeMux()
	mux.Handle("GET /internal/v1/held", heldNode(holds()))
	mux.HandleFunc("DELETE /internal/v1/sandboxes/sb1", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	s.addNode(mux)
	s.addSandbox("sb1", "a")
	was := destroyMarkTTL
	defer func() { destroyMarkTTL = was }()
	for _, step := range []struct {
		ttl  time.Duration
		want string
	}{{was, proto.StateRunning}, {0, proto.StateLost}} {
		destroyMarkTTL = step.ttl
		if rec := s.call(t.Context(), "a", "DELETE", "/v1/sandboxes/sb1", ""); rec.Code < 500 {
			t.Fatalf("delete answered %d", rec.Code)
		}
		if err := s.checkHeld(t.Context(), "n1", nil); err != nil {
			t.Fatal(err)
		}
		if got := s.stateOf("sb1"); got != step.want {
			t.Errorf("with a mark that lasts %s the sandbox is %q, want %q", step.ttl, got, step.want)
		}
	}
}

// The node's reason is kept with the record and shown wherever the sandbox is.
func TestLostSandboxTellsWhy(t *testing.T) {
	const why = "it ran out of memory (576 MiB)"
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(heldNode(func(w http.ResponseWriter) {
		json.NewEncoder(w).Encode(proto.HeldSandboxes{SandboxIDs: &[]string{}, Ended: map[string]string{
			"sb1": why, "sb3": "a\x1b[31m\nb" + strings.Repeat("é", 500),
		}})
	}))
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		s.addSandbox(id, "a")
	}
	if err := s.checkHeld(t.Context(), "n1", nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"sb1": why, "sb2": "", "sb3": "a[31mb" + strings.Repeat("é", maxReason-6),
	} {
		sb, err := s.cfg.Store.GetSandbox(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if got := toProto(sb); got.State != proto.StateLost || got.StateReason != want {
			t.Errorf("%s: %q %q, want lost, %q", id, got.State, got.StateReason, want)
		}
		if want == "" {
			want = "its node restarted without it"
		}
		_, _, err = s.findSandbox(t.Context(), caller{owner: "a"}, id)
		if err == nil || err.Error() != "sandbox "+id+" was lost: "+want {
			t.Errorf("%s: %v", id, err)
		}
	}
}

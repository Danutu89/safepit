package gateway

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// runNode starts commands as a node does; the test says when they end.
type runNode struct {
	*ownerNode
	mu      sync.Mutex
	runs    map[string]*proto.SandboxRun
	fail    string // why it can't start any
	body    string // of the last create
	started int
	deleted []string
	onStart func(id string) // before it answers
}

func (n *runNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, _ := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes")
	id := strings.Trim(path, "/")
	switch {
	case r.Method == http.MethodPost && path == "":
		var req proto.NodeCreateRequest
		var b bytes.Buffer
		b.ReadFrom(r.Body)
		json.Unmarshal(b.Bytes(), &req)
		n.mu.Lock()
		n.body = b.String()
		if req.Run != nil && n.fail != "" {
			defer n.mu.Unlock()
			writeJSON(w, http.StatusUnprocessableEntity, proto.Error{Error: n.fail, Code: proto.CodeRunFailed})
			return
		}
		ns := proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"}
		if req.Run != nil {
			ns.Run = &proto.SandboxRun{State: proto.RunRunning, PID: 412, StartedAt: time.Now().UTC(), OnExit: req.Run.OnExit}
			n.runs[req.ID] = ns.Run
		}
		n.started++
		hook := n.onStart
		n.mu.Unlock()
		if hook != nil {
			hook(req.ID)
		}
		writeJSON(w, http.StatusOK, ns)
	case r.Method == http.MethodGet && path == "":
		n.mu.Lock()
		defer n.mu.Unlock()
		list := []proto.NodeSandbox{}
		for id, run := range n.runs {
			list = append(list, proto.NodeSandbox{ID: id, State: proto.StateRunning, Run: run})
		}
		writeJSON(w, http.StatusOK, list)
	case r.Method == http.MethodDelete && !strings.Contains(id, "/"):
		n.mu.Lock()
		defer n.mu.Unlock()
		n.deleted = append(n.deleted, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		n.ownerNode.ServeHTTP(w, r)
	}
}

func (n *runNode) gone() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.deleted, " ")
}

func runServer(t *testing.T, st store.Store, mod func(*Config)) (*testServer, *runNode) {
	t.Helper()
	s, inner := ownerServer(t, st, false, mod)
	n := &runNode{ownerNode: inner, runs: map[string]*proto.SandboxRun{}}
	ts := httptest.NewServer(n)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	return s, n
}

// ends is what the node tells when the command of a sandbox has ended.
func (s *testServer) ends(id, event string, code int, at time.Time) {
	s.t.Helper()
	s.node("events", proto.NodeEvents{Events: []proto.NodeEvent{{ID: event, SandboxID: id, Type: proto.EventSandboxExited, At: time.Now().UTC(),
		Run: &proto.SandboxRun{State: proto.RunExited, PID: 412, ExitedAt: &at, ExitCode: &code}}}})
}

const longRun = `{"run":{"shell":"job","stdin":"run-stdin-secret","on_exit":{"delete_after_sec":600}}}`

func TestRun(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	id := s.make("a", longRun)
	sb := s.sandbox("a", id)
	if sb.Run == nil || sb.Run.State != proto.RunRunning || sb.Run.PID != 412 || sb.Run.OnExit.DeleteAfterSec != 600 || sb.ExpiresAt != nil {
		t.Fatalf("%+v %+v", sb, sb.Run)
	}
	if !strings.Contains(n.body, `"stdin":"run-stdin-secret"`) {
		t.Errorf("the node got %s", n.body)
	}
	for _, op := range [][2]string{{"POST", "/fork"}, {"POST", "/rebuild"}, {"POST", "/snapshots"}} {
		s.refused(409, "conflict", "a", op[0], "/v1/sandboxes/"+id+op[1], "")
	}

	at := time.Now().Add(-time.Second).UTC().Truncate(time.Microsecond)
	s.ends(id, "evt_one", 7, at)
	s.ends(id, "evt_one", 7, at) // its answer got lost
	s.ends(id, "evt_two", 0, at) // another start of the node
	sb = s.sandbox("a", id)
	r := sb.Run
	if r.State != proto.RunExited || r.ExitCode == nil || *r.ExitCode != 7 || r.ExitedAt.Before(r.StartedAt) || sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(r.ExitedAt.Add(10*time.Minute)) {
		t.Fatalf("%+v until %v", r, sb.ExpiresAt)
	}
	p := s.events("")
	if got := types(p); got != "created:create started:create exited" {
		t.Fatalf("%s", got)
	}
	if ev := p.Events[2]; ev.ID != "evt_one" || ev.Data.Run == nil || *ev.Data.Run.ExitCode != 7 || ev.Data.SandboxID != id {
		t.Errorf("%+v", ev)
	}
	child := s.fork("a", id)
	if child.Run != nil {
		t.Errorf("a fork has a command: %+v", child.Run)
	}
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+child.ID, "")

	s.reapExpired(time.Now().Add(9 * time.Minute))
	if n.gone() != child.ID {
		t.Fatal("deleted before its time")
	}
	s.reapExpired(time.Now().Add(11 * time.Minute))
	s.want(404, "a", "GET", "/v1/sandboxes/"+id, "")
	if got := types(s.events("")); !strings.HasSuffix(got, " deleted:exited") {
		t.Errorf("%s", got)
	}
}

func TestRunIsDeletedAtOnce(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	id := s.make("a", `{"timeout_sec":3600,"run":{"cmd":["job"],"on_exit":{"delete_after_sec":0}}}`)
	s.ends(id, "evt_one", 0, time.Now())
	until(t, "deleted", func() bool { return n.gone() == id })
	until(t, "told", func() bool { return strings.HasSuffix(types(s.events("")), "exited deleted:exited") })
}

func TestRunStaysWithoutOnExit(t *testing.T) {
	s, _ := runServer(t, store.NewMemory(), nil)
	id := s.make("a", `{"run":{"cmd":["job"]}}`)
	s.ends(id, "evt_one", 0, time.Now())
	if sb := s.sandbox("a", id); sb.Run.State != proto.RunExited || sb.ExpiresAt != nil {
		t.Errorf("%+v until %v", sb.Run, sb.ExpiresAt)
	}
}

// Whoever wants to look into a job gives its sandbox more time.
func TestRunIsKeptByAPatch(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	id := s.make("a", longRun)
	s.ends(id, "evt_one", 1, time.Now())
	s.want(200, "a", "PATCH", "/v1/sandboxes/"+id, `{"timeout_sec":3600}`)
	s.reapExpired(time.Now().Add(30 * time.Minute))
	if n.gone() != "" {
		t.Fatal("it was deleted")
	}
	s.reapExpired(time.Now().Add(2 * time.Hour))
	if got := types(s.events("")); !strings.HasSuffix(got, "exited deleted:timeout") {
		t.Errorf("%s", got)
	}
}

// The sandbox never outlives its own end for the command.
func TestRunHasAnEarlierEnd(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	id := s.make("a", `{"timeout_sec":60,"run":{"shell":"job","on_exit":{"delete_after_sec":600}}}`)
	s.ends(id, "evt_one", 0, time.Now())
	s.reapExpired(time.Now().Add(2 * time.Minute))
	if got := types(s.events("")); n.gone() != id || !strings.HasSuffix(got, "exited deleted:timeout") {
		t.Errorf("%s", got)
	}
	id = s.make("a", `{"timeout_sec":60,"run":{"shell":"job"}}`)
	s.reapExpired(time.Now().Add(2 * time.Minute))
	if got := types(s.events("")); !strings.HasSuffix(got, "started:create deleted:timeout") {
		t.Errorf("%s: %s", id, got)
	}
}

func TestRunThatFails(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	n.fail = `run: "nope": executable file not found`
	e := s.refused(422, proto.CodeRunFailed, "a", "POST", "/v1/sandboxes", `{"run":{"cmd":["nope"],"stdin":"run-stdin-secret"}}`)
	if !strings.Contains(e.Error, "not found") || strings.Contains(e.Error, "secret") {
		t.Errorf("%+v", e)
	}
	if list, _ := s.listSandboxes(t.Context(), caller{owner: "a"}); len(list) != 0 {
		t.Errorf("%+v", list)
	}
	for _, bad := range []string{
		`{}`, `{"cmd":["a"],"shell":"b"}`, `{"cmd":[""]}`, `{"shell":"a","timeout_ms":-1}`, `{"shell":"a","on_exit":{"delete_after_sec":-1}}`,
		`{"shell":"a","on_exit":{"delete_after_sec":86401}}`, `{"shell":"a","background":true}`, `{"shell":"a","on_exit":{"stop":true}}`,
	} {
		s.refused(400, "invalid_request", "a", "POST", "/v1/sandboxes", `{"run":`+bad+`}`)
	}
	if n.started != 0 {
		t.Error("one was started")
	}
}

// A node from before run would start the sandbox and leave the command out.
func TestRunNeedsANewNode(t *testing.T) {
	st := store.NewMemory()
	s, n := runServer(t, st, nil)
	row, _ := st.GetNode(t.Context(), "n1")
	row.Features = storedFeatures([]string{proto.NodeFeatureStates, proto.NodeFeatureAgentAccounts})
	st.UpsertNode(t.Context(), row)
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", longRun)
	s.make("a", `{}`)
	if n.started != 1 {
		t.Errorf("%d were started", n.started)
	}
}

// The same request again is the same sandbox; and nothing that is kept says what
// the command got.
func TestRunOnceForAKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var log bytes.Buffer
	var logMu sync.Mutex
	s, n := runServer(t, st, func(c *Config) {
		c.PolicyKey = testClusterSecret
		c.Logger = slog.New(slog.NewTextHandler(writeFunc(func(b []byte) (int, error) {
			logMu.Lock()
			defer logMu.Unlock()
			return log.Write(b)
		}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	send := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://api.test.local/v1/sandboxes", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.keys["a"])
		req.Header.Set(proto.HeaderIdempotencyKey, "job-1")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	first, second := send(longRun), send(longRun)
	if first.Code != 201 || second.Code != 201 || second.Header().Get(proto.HeaderReplayed) != "true" || first.Body.String() != second.Body.String() || n.started != 1 {
		t.Fatalf("%d %d, %d started: %s", first.Code, second.Code, n.started, second.Body)
	}
	other := strings.Replace(longRun, "run-stdin-secret", "another", 1)
	if rec := send(other); rec.Code != 409 || !strings.Contains(rec.Body.String(), proto.CodeKeyReused) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	var sb proto.Sandbox
	readJSON(t, first.Body.String(), &sb)
	s.ends(sb.ID, "evt_one", 0, time.Now())
	events, _ := json.Marshal(s.events(""))

	call, _, err := st.BeginCall(t.Context(), store.IdempotentCall{ID: store.HashKey("a\x00\x00job-1"), Token: "x", LockedUntil: time.Now().Add(time.Minute), ExpiresAt: time.Now().Add(time.Hour)}, time.Now())
	if err != nil || call.Fingerprint == "" {
		t.Fatalf("%+v %v", call, err)
	}
	if call.Fingerprint == store.HashKey("POST /v1/sandboxes\n"+longRun) {
		t.Error("the request can be guessed from what is kept of it")
	}
	var kept strings.Builder
	files, _ := filepath.Glob(path + "*") // the write-ahead log too
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		kept.Write(b)
	}
	if !strings.Contains(kept.String(), sb.ID) {
		t.Fatalf("the store isn't in %v", files)
	}
	logMu.Lock()
	defer logMu.Unlock()
	for where, text := range map[string]string{"the store": kept.String(), "the log": log.String(), "the events": string(events), "the answer": first.Body.String()} {
		if strings.Contains(text, "run-stdin-secret") {
			t.Errorf("%s has what the command read", where)
		}
	}
}

// The node tells the end of a short command before the gateway has written down
// that there is a sandbox: it has to tell it again.
func TestRunEndsDuringTheCreate(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	early := make(chan int, 1)
	n.onStart = func(id string) {
		b, _ := json.Marshal(proto.NodeEvents{Events: []proto.NodeEvent{{ID: "evt_early", SandboxID: id, Type: proto.EventSandboxExited, At: time.Now(),
			Run: &proto.SandboxRun{State: proto.RunExited, ExitCode: new(int)}}}})
		req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/n1/events", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		early <- rec.Code
	}
	id := s.make("a", longRun)
	if code := <-early; code != 503 {
		t.Fatalf("%d", code)
	}
	if sb := s.sandbox("a", id); sb.Run.State != proto.RunRunning {
		t.Fatalf("%+v", sb.Run)
	}
	s.ends(id, "evt_early", 0, time.Now())
	if got := types(s.events("")); got != "created:create started:create exited" {
		t.Errorf("%s", got)
	}
}

// Without events and webhooks the end still counts.
func TestRunWithoutListeners(t *testing.T) {
	st := store.NewMemory()
	s, n := policyServer(t, st, nil)
	rn := &runNode{ownerNode: &ownerNode{policyNode: n, state: map[string]string{}}, runs: map[string]*proto.SandboxRun{}}
	ts := httptest.NewServer(rn)
	defer ts.Close()
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	row, _ := st.GetNode(t.Context(), "n1")
	row.Features, row.TokenHash = storedFeatures(proto.NodeFeatures), store.HashKey("tok")
	st.UpsertNode(t.Context(), row)
	id := s.make("a", longRun)
	s.ends(id, "evt_one", 3, time.Now())
	if sb := s.sandbox("a", id); sb.Run.State != proto.RunExited || sb.ExpiresAt == nil {
		t.Errorf("%+v", sb.Run)
	}
}

func TestRunOfALostSandbox(t *testing.T) {
	st := store.NewMemory()
	s, _ := runServer(t, st, nil)
	id := s.make("a", longRun)
	sb, _ := st.GetSandbox(t.Context(), id)
	if marked, err := s.markLost(t.Context(), sb, "its VM ended"); err != nil || !marked {
		t.Fatal(marked, err)
	}
	got := s.sandbox("a", id)
	if got.State != proto.StateLost || got.Run.State != proto.RunInterrupted || got.Run.ExitCode != nil || !strings.Contains(got.Run.Error, "its VM ended") || got.ExpiresAt == nil {
		t.Fatalf("%+v %+v", got, got.Run)
	}
	s.reapExpired(time.Now().Add(11 * time.Minute))
	if got := types(s.events("")); !strings.HasSuffix(got, "lost:its VM ended exited deleted:exited") {
		t.Errorf("%s", got)
	}

	// The gateway that marked it stopped right after that.
	id = s.make("a", longRun)
	if ok, err := st.MarkSandboxLost(t.Context(), id, "why"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	s.reapExpired(time.Now())
	if got := s.sandbox("a", id); got.Run.State != proto.RunInterrupted {
		t.Errorf("%+v", got.Run)
	}
}

// An end that the node told to nobody is found out.
func TestRunThatWasNotTold(t *testing.T) {
	st := store.NewMemory()
	s, n := runServer(t, st, nil)
	ended, forgotten, runs := s.make("a", longRun), s.make("a", longRun), s.make("a", longRun)
	code := 4
	n.mu.Lock()
	n.runs[ended] = &proto.SandboxRun{State: proto.RunExited, ExitCode: &code}
	n.runs[forgotten] = nil
	n.mu.Unlock()
	if err := s.checkRuns(t.Context(), "n1"); err != nil {
		t.Fatal(err)
	}
	if r := s.sandbox("a", ended).Run; r.State != proto.RunExited || *r.ExitCode != 4 {
		t.Errorf("%+v", r)
	}
	if r := s.sandbox("a", forgotten).Run; r.State != proto.RunInterrupted {
		t.Errorf("%+v", r)
	}
	if r := s.sandbox("a", runs).Run; r.State != proto.RunRunning {
		t.Errorf("%+v", r)
	}

	// Not again at once; and a node that went back to an older version is left alone.
	n.mu.Lock()
	n.runs[runs] = nil
	n.mu.Unlock()
	s.checkRuns(t.Context(), "n1")
	s.runChecks.Clear()
	row, _ := st.GetNode(t.Context(), "n1")
	row.Features = ""
	st.UpsertNode(t.Context(), row)
	s.checkRuns(t.Context(), "n1")
	if r := s.sandbox("a", runs).Run; r.State != proto.RunRunning {
		t.Errorf("%+v", r)
	}
}

// Nothing of a suspended owner is deleted, also not for this.
func TestRunOfASuspendedOwner(t *testing.T) {
	s, n := runServer(t, store.NewMemory(), nil)
	id := s.make("a", `{"run":{"shell":"job","on_exit":{"delete_after_sec":0}}}`)
	admIn[proto.Owner](s, 200, "PUT", "/admin/v1/owners/a/suspension", `{"reason":"x"}`)
	s.ends(id, "evt_one", 0, time.Now())
	s.reapExpired(time.Now().Add(time.Minute))
	time.Sleep(50 * time.Millisecond)
	if n.gone() != "" {
		t.Error("it was deleted")
	}
}

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(b []byte) (int, error) { return f(b) }

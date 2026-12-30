package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// snapNode is a node with snapshots, as far as the gateway can tell. answer,
// when set, may answer in its place.
type snapNode struct {
	mu        sync.Mutex
	snapshots map[string]bool
	sandboxes map[string]bool
	calls     []string
	answer    func(w http.ResponseWriter, r *http.Request) bool
}

func (n *snapNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/internal/v1/")
	parts := strings.Split(path, "/")
	n.calls = append(n.calls, r.Method+" "+path)
	if n.answer != nil && n.answer(w, r) {
		return
	}
	run := func(id string) proto.NodeSandbox {
		n.sandboxes[id] = true
		return proto.NodeSandbox{ID: id, State: proto.StateRunning, Runtime: "local"}
	}
	decode := func(v any) { _ = json.NewDecoder(r.Body).Decode(v) }
	last := parts[len(parts)-1]
	switch {
	case r.Method == http.MethodPost && path == "sandboxes", last == "sandboxes" && parts[0] == "snapshots":
		var req proto.NodeCreateRequest
		decode(&req)
		writeJSON(w, http.StatusOK, run(req.ID))
	case last == "save":
		var req proto.NodeSaveRequest
		decode(&req)
		n.snapshots[req.SnapshotID] = true
		writeJSON(w, http.StatusOK, proto.NodeSnapshot{Runtime: "local", RootOnly: req.RootOnly, VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096, SizeBytes: 1})
	case last == "restore":
		writeJSON(w, http.StatusOK, run(parts[1]))
	case last == "fork":
		var req proto.NodeForkRequest
		decode(&req)
		writeJSON(w, http.StatusOK, run(req.NewID))
	case last == "forks":
		var req proto.NodeForksRequest
		decode(&req)
		var out []proto.NodeSandbox
		for _, f := range req.Forks {
			out = append(out, run(f.NewID))
		}
		writeJSON(w, http.StatusOK, out)
	case r.Method == http.MethodDelete && path == "snapshots":
		delete(n.snapshots, strings.Trim(strings.TrimPrefix(r.URL.Query().Get("prefix"), "snapshots/"), "/"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		delete(n.sandboxes, parts[1])
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (n *snapNode) set(answer func(w http.ResponseWriter, r *http.Request) bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.answer, n.calls = answer, nil
}

func (n *snapNode) has() (snapshots, sandboxes int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.snapshots), len(n.sandboxes)
}

func snapServer(t *testing.T, st store.Store) (*testServer, *snapNode) {
	t.Helper()
	s := newTestServer(t, st, nil)
	if err := st.UpsertNode(t.Context(), store.Node{ID: "n1", Runtime: "local", State: "ready", Capacity: 100, LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	node := &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}
	ts := httptest.NewServer(node)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	return s, node
}

func (s *testServer) save(key, id, name string) proto.Snapshot {
	s.t.Helper()
	var sn proto.Snapshot
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, key, "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"`+name+`"}`)), &sn); err != nil {
		s.t.Fatal(err)
	}
	return sn
}

// Whoever can't see the sandbox can't see its snapshot either.
func TestSnapshotsAreTheirOwners(t *testing.T) {
	s, _ := snapServer(t, store.NewMemory())
	s.addKey("k", &proto.KeyPolicy{}, "")
	ofA, ofK := s.make("a", `{}`), s.make("k", `{}`)
	base := s.save("a", ofA, "base")
	s.save("k", ofK, "mine")
	s.addKey("bound", nil, ofA)

	s.want(http.StatusNotFound, "k", "POST", "/v1/sandboxes/"+ofA+"/snapshots", `{"name":"x"}`)
	for _, who := range []string{"k", "b"} {
		for _, ref := range []string{"base", base.ID} {
			s.want(http.StatusNotFound, who, "GET", "/v1/snapshots/"+ref, "")
			s.want(http.StatusNotFound, who, "DELETE", "/v1/snapshots/"+ref, "")
			s.want(http.StatusNotFound, who, "GET", "/v1/snapshots/"+ref+"/files", "")
			s.want(http.StatusNotFound, who, "POST", "/v1/sandboxes", `{"snapshot":"`+ref+`"}`)
		}
	}
	s.want(http.StatusNotFound, "k", "POST", "/v1/sandboxes/"+ofK+"/restore", `{"snapshot":"base"}`)
	for who, want := range map[string]int{"a": 2, "k": 1, "b": 0} {
		var l []proto.Snapshot
		if err := json.Unmarshal([]byte(s.want(http.StatusOK, who, "GET", "/v1/snapshots", "")), &l); err != nil || len(l) != want {
			t.Errorf("%s sees %+v (%v), want %d", who, l, err, want)
		}
	}
	if rec := s.call(t.Context(), "bound", "GET", "/v1/snapshots", ""); rec.Code < 400 {
		t.Errorf("a token bound to a sandbox lists snapshots: %d", rec.Code)
	}
	// The node downloads an image itself, past the egress policy of the key.
	s.want(http.StatusForbidden, "k", "POST", "/v1/snapshots/import", `{"image":"alpine","name":"img"}`)
	s.want(http.StatusCreated, "k", "POST", "/v1/sandboxes", `{"snapshot":"mine"}`)
}

func TestSizeOfSandboxFromSnapshot(t *testing.T) {
	files := store.Snapshot{Name: "f", RootOnly: true, VCPUs: 2, MemoryMiB: 1024, DiskMiB: 6000, Config: `{"env":{"A":"image","SECRET":"image"}}`}
	egress := &proto.EgressPolicy{Credentials: []proto.Credential{{Env: map[string]string{"SECRET": "placeholder"}}}}
	got, err := fromSnapshot(proto.CreateSandboxRequest{MemoryMiB: 512, Env: map[string]string{"B": "b"}}, files, egress)
	if err != nil || got.VCPUs != 2 || got.MemoryMiB != 512 || got.DiskMiB != 6000 {
		t.Errorf("%+v %v", got, err)
	}
	if len(got.Env) != 2 || got.Env["A"] != "image" || got.Env["B"] != "b" {
		t.Errorf("environment: %v", got.Env)
	}
	if _, err := fromSnapshot(proto.CreateSandboxRequest{DiskMiB: 5999}, files, nil); err == nil {
		t.Error("a disk smaller than its files")
	}
	whole := store.Snapshot{Name: "w", VCPUs: 2, MemoryMiB: 1024, DiskMiB: 6000}
	if got, err := fromSnapshot(proto.CreateSandboxRequest{VCPUs: 2}, whole, nil); err != nil || got.MemoryMiB != 1024 || got.DiskMiB != 6000 {
		t.Errorf("%+v %v", got, err)
	}
	for _, req := range []proto.CreateSandboxRequest{{VCPUs: 1}, {MemoryMiB: 512}, {DiskMiB: 9000}} {
		if _, err := fromSnapshot(req, whole, nil); err == nil {
			t.Errorf("%+v: the memory of a sandbox has one size", req)
		}
	}
}

func fail(code int, msg string, ops ...string) func(w http.ResponseWriter, r *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !slices.ContainsFunc(ops, func(op string) bool { return strings.HasSuffix(r.Method+" "+r.URL.Path, op) }) {
			return false
		}
		if code == 0 { // it did the work, and the answer was lost
			panic(http.ErrAbortHandler)
		}
		writeJSON(w, code, proto.Error{Error: msg})
		return true
	}
}

// A snapshot that could not be made leaves neither files nor a taken name.
func TestSnapshotThatFails(t *testing.T) {
	s, node := snapServer(t, store.NewMemory())
	id := s.make("a", `{}`)
	saveIt := func(code int) {
		t.Helper()
		s.want(code, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"base"}`)
	}
	list := func() []store.Snapshot {
		t.Helper()
		l, err := s.cfg.Store.ListSnapshots(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	node.set(fail(http.StatusInternalServerError, "the disk is full", "/save"))
	saveIt(http.StatusInternalServerError)
	if l := list(); len(l) != 0 {
		t.Errorf("refused: %+v", l)
	}
	node.set(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/save") {
			return false
		}
		node.snapshots["written"] = true
		panic(http.ErrAbortHandler)
	})
	saveIt(http.StatusBadGateway)
	if l := list(); len(l) != 0 || !slices.Contains(node.calls, "DELETE snapshots") {
		t.Errorf("the answer was lost: %+v after %v", l, node.calls)
	}
	node.set(fail(0, "", "/save", "DELETE /internal/v1/snapshots"))
	saveIt(http.StatusBadGateway)
	if l := list(); len(l) != 1 || l[0].State != proto.SnapshotError {
		t.Errorf("the node may have the files, so the record has to stay: %+v", l)
	}
	s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes", `{"snapshot":"base"}`)
	saveIt(http.StatusBadGateway) // the files are still there
	node.set(nil)
	saveIt(http.StatusCreated)
	if l := list(); len(l) != 1 || l[0].State != proto.SnapshotReady {
		t.Errorf("%+v", l)
	}
}

func TestSnapshotRefusals(t *testing.T) {
	st := store.NewMemory()
	s, node := snapServer(t, st)
	id := s.make("a", `{}`)
	s.save("a", id, "base")
	change := func(f func(*store.Sandbox)) {
		t.Helper()
		sb, err := st.GetSandbox(t.Context(), id)
		if err == nil {
			f(&sb)
			err = st.UpdateSandbox(t.Context(), sb)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", `{"snapshot":"base","agent_auth":["codex"]}`)

	// A preview that anybody opens must not become that of a desktop.
	desk := store.Snapshot{ID: "snapdesk", OwnerID: "a", Name: "desk", NodeID: "n1", Runtime: "local", TemplateID: "desktop", State: proto.SnapshotReady, RootOnly: true}
	if err := st.CreateSnapshot(t.Context(), desk, 0); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes/"+id+"/restore", `{"snapshot":"desk"}`)
	s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", `{"snapshot":"desk","preview_auth":"public"}`)
	change(func(sb *store.Sandbox) { sb.PreviewAuth = "token" })
	var got proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "a", "POST", "/v1/sandboxes/"+id+"/restore", `{"snapshot":"desk"}`)), &got); err != nil || got.Template != "desktop" {
		t.Errorf("%+v %v", got, err)
	}

	node.set(func(w http.ResponseWriter, r *http.Request) bool { http.NotFound(w, r); return true })
	for _, c := range [][3]string{
		{"POST", "/v1/sandboxes/" + id + "/snapshots", `{"name":"new"}`},
		{"POST", "/v1/sandboxes/" + id + "/restore", `{"snapshot":"base"}`},
		{"POST", "/v1/sandboxes", `{"snapshot":"base"}`},
		{"GET", "/v1/snapshots/base/files", ""},
		{"POST", "/v1/sandboxes/" + id + "/fork", `{"count":2}`},
	} {
		if msg := s.want(http.StatusConflict, "a", c[0], c[1], c[2]); !strings.Contains(msg, "upgrade it") {
			t.Errorf("%s on an older node: %s", c[1], msg)
		}
	}
	if l, _ := st.ListSnapshots(t.Context(), "a"); len(l) != 2 {
		t.Errorf("%+v", l)
	}
	if l, _ := st.ListSandboxes(t.Context(), "a"); len(l) != 1 {
		t.Errorf("%+v", l)
	}
}

func TestDeleteSnapshotNeedsItsNode(t *testing.T) {
	st := store.NewMemory()
	s, _ := snapServer(t, st)
	put := func(name, node string, shared bool) {
		t.Helper()
		if err := st.CreateSnapshot(t.Context(), store.Snapshot{ID: "snap" + name, OwnerID: "a", Name: name, NodeID: node, Shared: shared, State: proto.SnapshotReady}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertNode(t.Context(), store.Node{ID: "away", State: "ready", LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	put("away", "away", false)
	put("removed", "removed", false)
	put("bucket", "removed", true)
	s.want(http.StatusServiceUnavailable, "a", "DELETE", "/v1/snapshots/away", "") // it still has the files
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/snapshots/removed", "")       // they went with the node
	s.want(http.StatusServiceUnavailable, "a", "DELETE", "/v1/snapshots/bucket", "")
	n, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.SnapshotsShared = true
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/snapshots/bucket", "")
	if l, _ := st.ListSnapshots(t.Context(), "a"); len(l) != 1 || l[0].Name != "away" {
		t.Errorf("%+v", l)
	}
}

func TestAbandonedSnapshot(t *testing.T) {
	st := store.NewMemory()
	s, node := snapServer(t, st)
	now := time.Now()
	for _, state := range []string{proto.SnapshotCreating, proto.SnapshotReady, proto.SnapshotError} {
		if err := st.CreateSnapshot(t.Context(), store.Snapshot{ID: "snap" + state, OwnerID: "a", Name: state, NodeID: "n1", State: state}, 0); err != nil {
			t.Fatal(err)
		}
	}
	s.want(http.StatusConflict, "a", "DELETE", "/v1/snapshots/creating", "") // somebody is at it
	node.snapshots["snapcreating"] = true
	s.reapExpired(now.Add(createTimeout))
	if n, _ := node.has(); n != 1 {
		t.Error("deleted while it could still be finished")
	}
	s.reapExpired(now.Add(createTimeout + createGrace + time.Minute))
	l, err := st.ListSnapshots(t.Context(), "")
	if n, _ := node.has(); err != nil || len(l) != 2 || n != 0 {
		t.Errorf("%+v %v, on the node %d", l, err, n)
	}

	// An import may have waited for its turn first.
	if err := st.CreateSnapshot(t.Context(), store.Snapshot{ID: "snapimage", OwnerID: "a", Name: "image", Image: "x", NodeID: "n1", State: proto.SnapshotCreating}, 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		late time.Duration
		left int
	}{{importTimeout(), 3}, {importTimeout() + createGrace + time.Minute, 2}} {
		s.reapExpired(now.Add(tc.late))
		if l, _ := st.ListSnapshots(t.Context(), ""); len(l) != tc.left {
			t.Errorf("after %v: %d snapshots, want %d", tc.late, len(l), tc.left)
		}
	}
}

// The node learns which imports are of one owner, and not of which.
func TestImportSaysWhichAreOfOneOwner(t *testing.T) {
	s, node := snapServer(t, store.NewMemory())
	marks := make(chan string, 3)
	node.set(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/import") {
			return false
		}
		var req proto.NodeImportRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		marks <- req.Owner
		writeJSON(w, http.StatusOK, proto.NodeSnapshot{Runtime: "local", RootOnly: true, SizeBytes: 1})
		return true
	})
	var got []string
	for i, owner := range []string{"a", "a", "b"} {
		s.want(http.StatusAccepted, owner, "POST", "/v1/snapshots/import", fmt.Sprintf(`{"image":"alpine","name":"i%d"}`, i))
		got = append(got, <-marks)
	}
	if got[0] == "" || got[0] != got[1] || got[0] == got[2] || len(got[0]) != 32 {
		t.Errorf("%q", got)
	}
}

// forkStore fails to store the state of the third sandbox that starts.
type forkStore struct {
	*store.Memory
	mu      sync.Mutex
	running map[string]int
}

func (f *forkStore) RecordSandbox(ctx context.Context, sb store.Sandbox, use store.UsageEvent, evs ...store.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb.State == proto.StateRunning {
		if _, ok := f.running[sb.ID]; !ok {
			f.running[sb.ID] = len(f.running)
		}
		if f.running[sb.ID] == 2 {
			return errors.New("the disk of the database is full")
		}
	}
	return f.Memory.RecordSandbox(ctx, sb, use, evs...)
}

// All of them or none, whatever it is that fails.
func TestForksThatFail(t *testing.T) {
	st := &forkStore{Memory: store.NewMemory(), running: map[string]int{}}
	s, node := snapServer(t, st)
	id := s.make("a", `{}`)
	check := func(what string) {
		t.Helper()
		l, err := st.ListSandboxes(t.Context(), "a")
		if _, n := node.has(); err != nil || len(l) != 1 || n != 1 {
			t.Errorf("%s: %+v %v, on the node %d", what, l, err, n)
		}
	}
	path := "/v1/sandboxes/" + id + "/fork"
	node.set(fail(http.StatusInternalServerError, "no", "/forks"))
	s.want(http.StatusInternalServerError, "a", "POST", path, `{"count":3}`)
	check("refused")
	node.set(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/forks") {
			return false
		}
		var req proto.NodeForksRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, f := range req.Forks {
			node.sandboxes[f.NewID] = true
		}
		panic(http.ErrAbortHandler)
	})
	s.want(http.StatusBadGateway, "a", "POST", path, `{"count":3}`)
	check("the answer was lost")
	node.set(nil)
	s.want(http.StatusInternalServerError, "a", "POST", path, `{"count":3}`)
	check("not recorded")
}

// A node that is still starting a copy when another one failed is waited for. If
// it were only told to delete the copy, that could get there before the request
// to start it, and the copy would take a place after the answer.
func TestForksThatFailElsewhereWaitForTheOthers(t *testing.T) {
	st := store.NewMemory()
	s, node := snapServer(t, st)
	other := &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}
	other.set(fail(http.StatusInternalServerError, "no", "/restore"))
	ts := httptest.NewServer(other)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n2", "tok", ts.URL))
	id := s.make("a", `{}`)
	for _, n := range []string{"n1", "n2"} {
		if err := st.UpsertNode(t.Context(), store.Node{ID: n, Runtime: "local", State: "ready", Capacity: 2, SnapshotsShared: true, LastHeartbeat: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	cancelled := false
	node.set(func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/snapshot"):
			writeJSON(w, http.StatusOK, proto.NodeSnapshotResponse{ManifestPrefix: "sandboxes/x/fork/"})
		case strings.HasSuffix(r.URL.Path, "/sandboxes/restore"):
			var req proto.NodeRestoreRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_, _ = io.Copy(io.Discard, r.Body) // or the server does not see a client that goes away
			select {
			case <-r.Context().Done():
				cancelled = true
			case <-time.After(200 * time.Millisecond):
			}
			node.sandboxes[req.ID] = true
			writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
		default:
			return false
		}
		return true
	})
	s.want(http.StatusInternalServerError, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":3,"elsewhere":"allow"}`)
	l, err := st.ListSandboxes(t.Context(), "a")
	if _, n := node.has(); err != nil || len(l) != 1 || n != 1 {
		t.Errorf("%+v %v, on the node %d", l, err, n)
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if cancelled {
		t.Error("the node was not waited for")
	}
	if !slices.ContainsFunc(node.calls, func(c string) bool { return strings.HasSuffix(c, "sandboxes/restore") }) {
		t.Errorf("no copy was started on the first node: %v", node.calls)
	}
}

func TestForksWithinKeyPolicy(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addKey("k", &proto.KeyPolicy{MaxConcurrent: 3}, "")
	id := s.make("k", `{}`)
	s.want(http.StatusTooManyRequests, "k", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":3}`)
	if node.created != 1 {
		t.Errorf("the node was asked for %d", node.created)
	}
}

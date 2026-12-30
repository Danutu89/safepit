package gateway

import (
	"encoding/json"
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

// volNode is a node with volumes, as far as the gateway can tell.
type volNode struct {
	*snapNode
	vmu     sync.Mutex
	volumes map[string]int // id -> MiB
	created []proto.NodeCreateRequest
	refuse  *proto.Error // of every call about volumes
	status  int
}

func (n *volNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, about := strings.CutPrefix(r.URL.Path, "/internal/v1/volumes")
	n.vmu.Lock()
	defer n.vmu.Unlock()
	if !about {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sandboxes") {
			var req proto.NodeCreateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			n.created = append(n.created, req)
			writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
			return
		}
		n.snapNode.ServeHTTP(w, r)
		return
	}
	if n.refuse != nil {
		writeJSON(w, n.status, n.refuse)
		return
	}
	var req proto.NodeVolumeRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	id := strings.TrimPrefix(path, "/")
	switch r.Method {
	case http.MethodPost:
		n.volumes[req.ID] = req.SizeMiB
	case http.MethodPatch:
		n.volumes[id] = req.SizeMiB
	case http.MethodDelete:
		delete(n.volumes, id)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (n *volNode) set(status int, e *proto.Error) {
	n.vmu.Lock()
	defer n.vmu.Unlock()
	n.status, n.refuse = status, e
}

func (n *volNode) has(id string) int {
	n.vmu.Lock()
	defer n.vmu.Unlock()
	return n.volumes[id]
}

// addVolNode joins a node; features is what it says of itself.
func addVolNode(t *testing.T, s *testServer, id string, features ...string) *volNode {
	t.Helper()
	if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: id, Runtime: "local", State: "ready", Capacity: 100, LastHeartbeat: time.Now(),
		TokenHash: store.HashKey("tok"), Features: storedFeatures(append(slices.Clone(proto.NodeFeatures), features...))}); err != nil {
		t.Fatal(err)
	}
	n := &volNode{snapNode: &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}, volumes: map[string]int{}}
	ts := httptest.NewServer(n)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn(id, "tok", ts.URL))
	return n
}

func (s *testServer) volume(code int, key, method, path, body string) proto.Volume {
	s.t.Helper()
	var v proto.Volume
	if err := json.Unmarshal([]byte(s.want(code, key, method, path, body)), &v); err != nil {
		s.t.Fatal(err)
	}
	return v
}

func TestVolumes(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	plain := addVolNode(t, s, "n0") // it comes first, and has none
	s.refused(http.StatusNotImplemented, proto.CodeNotSupported, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":1024}`)
	node := addVolNode(t, s, "n1", proto.NodeFeatureVolumes)

	v := s.volume(201, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":1024}`)
	if v.ID == "" || v.Name != "site" || v.State != proto.VolumeReady || v.SizeMiB != 1024 || v.NodeID != "n1" || v.SandboxID != "" || node.has(v.ID) != 1024 {
		t.Fatalf("%+v", v)
	}
	s.want(409, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":1024}`)
	for _, bad := range []string{`{"name":"Site","size_mib":1024}`, `{"name":"x"}`, `{"name":"x","size_mib":63}`, `{"name":"x","size_mib":1048577}`, `{"size_mib":1024}`,
		`{"name":"` + v.ID + `","size_mib":1024}`, `{"name":"x","size_mib":1024,"node":"n1"}`} {
		s.want(400, "a", "POST", "/v1/volumes", bad)
	}

	// A sandbox with it starts where it is, and has it until it is deleted.
	id := s.make("a", `{"volumes":[{"volume":"site","path":"/data"}]}`)
	got := node.created[len(node.created)-1]
	if len(got.Volumes) != 1 || got.Volumes[0] != (proto.VolumeMount{Volume: v.ID, Path: "/data"}) || len(plain.created) != 0 {
		t.Fatalf("the node got %+v", got)
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")), &sb); err != nil || !slices.Equal(sb.Volumes, got.Volumes) || sb.NodeID != "n1" {
		t.Fatalf("%+v, %v", sb, err)
	}
	if v := s.volume(200, "a", "GET", "/v1/volumes/"+v.ID, ""); v.SandboxID != id {
		t.Fatalf("%+v", v)
	}
	before := len(node.created)
	e := s.refused(409, proto.CodeVolumeInUse, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"site","path":"/data"}]}`)
	if !strings.Contains(e.Error, id) || e.Retryable {
		t.Errorf("%+v", e)
	}
	s.refused(409, proto.CodeVolumeInUse, "a", "DELETE", "/v1/volumes/site", "")
	s.refused(409, proto.CodeVolumeInUse, "a", "PATCH", "/v1/volumes/site", `{"size_mib":2048}`)
	if l, _ := st.ListSandboxes(t.Context(), "a"); len(l) != 1 || len(node.created) != before || node.has(v.ID) != 1024 {
		t.Fatalf("a refusal did something: %+v", l)
	}

	// What it can't do is refused before its node is asked.
	for _, c := range [][2]string{{"/fork", ""}, {"/fork", `{"count":2}`}, {"/snapshots", `{"name":"s"}`}, {"/restore", `{"snapshot":"s"}`}} {
		s.refused(409, proto.CodeNotSupported, "a", "POST", "/v1/sandboxes/"+id+c[0], c[1])
	}
	s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"files","root_only":true}`)

	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
	if v := s.volume(200, "a", "PATCH", "/v1/volumes/site", `{"size_mib":2048}`); v.SizeMiB != 2048 || node.has(v.ID) != 2048 {
		t.Fatalf("%+v", v)
	}
	s.want(200, "a", "PATCH", "/v1/volumes/site", `{"size_mib":2048}`)
	s.want(400, "a", "PATCH", "/v1/volumes/site", `{"size_mib":1024}`)
	s.want(400, "a", "PATCH", "/v1/volumes/site", `{}`)
	s.make("a", `{"snapshot":"files","volumes":[{"volume":"`+v.ID+`","path":"/srv/www"}]}`)

	for _, bad := range []string{`[{"path":"/data"}]`, `[{"volume":"site"}]`, `[{"volume":"site","path":"/etc"}]`, `[{"volume":"site","path":"/a"},{"volume":"b","path":"/b"}]`} {
		s.want(400, "a", "POST", "/v1/sandboxes", `{"volumes":`+bad+`}`)
	}
	s.want(404, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"none","path":"/data"}]}`)
}

func TestVolumesAreTheirOwners(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	addVolNode(t, s, "n1", proto.NodeFeatureVolumes)
	s.addKey("k", &proto.KeyPolicy{}, "")
	v := s.volume(201, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":64}`)
	s.volume(201, "k", "POST", "/v1/volumes", `{"name":"mine","size_mib":64}`)
	s.addKey("bound", nil, s.make("a", `{}`))
	for _, who := range []string{"k", "b"} {
		for _, ref := range []string{"site", v.ID} {
			s.want(404, who, "GET", "/v1/volumes/"+ref, "")
			s.want(404, who, "DELETE", "/v1/volumes/"+ref, "")
			s.want(404, who, "PATCH", "/v1/volumes/"+ref, `{"size_mib":128}`)
			s.want(404, who, "POST", "/v1/sandboxes", `{"volumes":[{"volume":"`+ref+`","path":"/data"}]}`)
		}
	}
	for who, want := range map[string]int{"a": 2, "k": 1, "b": 0} {
		var l []proto.Volume
		if err := json.Unmarshal([]byte(s.want(200, who, "GET", "/v1/volumes", "")), &l); err != nil || len(l) != want {
			t.Errorf("%s sees %+v (%v), want %d", who, l, err, want)
		}
	}
	if rec := s.call(t.Context(), "bound", "GET", "/v1/volumes", ""); rec.Code < 400 {
		t.Errorf("a token bound to a sandbox lists volumes: %d", rec.Code)
	}
}

// Whatever its node says, no volume is lost or left without a record.
func TestVolumeWhenItsNodeFails(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	node := addVolNode(t, s, "n1", proto.NodeFeatureVolumes)
	list := func(want int) []store.Volume {
		t.Helper()
		l, err := st.ListVolumes(t.Context(), "")
		if err != nil || len(l) != want {
			t.Fatalf("%+v, %v; want %d", l, err, want)
		}
		return l
	}
	node.set(500, &proto.Error{Error: "the server has no mkfs.ext4"})
	s.want(500, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":64}`)
	if l := list(1); l[0].State != proto.VolumeCreating { // the node could not say that nothing is left
		t.Fatalf("%+v", l)
	}
	s.want(409, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"site","path":"/data"}]}`)
	s.want(409, "a", "DELETE", "/v1/volumes/site", "") // it may still be at it
	if err := st.DeleteVolume(t.Context(), list(1)[0].ID); err != nil {
		t.Fatal(err)
	}

	node.set(0, nil)
	v := s.volume(201, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":64}`)
	// A VM still has it, which only the node knows: nothing changes.
	node.set(409, &proto.Error{Error: "in use", Code: proto.CodeVolumeInUse})
	s.refused(409, proto.CodeVolumeInUse, "a", "DELETE", "/v1/volumes/site", "")
	s.refused(409, proto.CodeVolumeInUse, "a", "PATCH", "/v1/volumes/site", `{"size_mib":128}`)
	if l := list(1); l[0].State != proto.VolumeReady || l[0].SizeMiB != 64 {
		t.Fatalf("%+v", l)
	}
	// Nobody knows how far a delete came: it can't be used, only deleted again.
	node.set(502, &proto.Error{Error: "cut"})
	s.want(502, "a", "DELETE", "/v1/volumes/site", "")
	if l := list(1); l[0].State != proto.VolumeDeleting {
		t.Fatalf("%+v", l)
	}
	s.want(409, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"site","path":"/data"}]}`)
	node.set(0, nil)
	s.want(204, "a", "DELETE", "/v1/volumes/site", "")
	list(0)
	if node.has(v.ID) != 0 {
		t.Fatal("the node still has it")
	}

	// A create that its node refuses gives the volume back.
	s.volume(201, "a", "POST", "/v1/volumes", `{"name":"site","size_mib":64}`)
	if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: "sbx", OwnerID: "a", TemplateID: "base", NodeID: "n1", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AcquireVolume(t.Context(), list(1)[0].ID, "sbx"); err != nil {
		t.Fatal(err)
	}
	s.refused(409, proto.CodeVolumeInUse, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"site","path":"/data"}]}`)
	if ok, err := st.MarkSandboxLost(t.Context(), "sbx", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s.make("a", `{"volumes":[{"volume":"site","path":"/data"}]}`)

	// A node that is not there can't lose anything, and one that is gone has.
	for _, v := range []store.Volume{{ID: "volaway", Name: "away", NodeID: "away"}, {ID: "volgone", Name: "gone", NodeID: "gone"}} {
		v.OwnerID, v.State, v.SizeMiB = "a", proto.VolumeReady, 64
		if err := st.CreateVolume(t.Context(), v, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertNode(t.Context(), store.Node{ID: "away", State: "ready", LastHeartbeat: time.Now(), Features: proto.NodeFeatureVolumes}); err != nil {
		t.Fatal(err)
	}
	s.want(503, "a", "DELETE", "/v1/volumes/away", "")
	if v, err := st.GetVolume(t.Context(), "a", "away"); err != nil || v.State != proto.VolumeReady {
		t.Fatalf("%+v, %v", v, err)
	}
	s.want(503, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"away","path":"/data"}]}`)
	s.want(204, "a", "DELETE", "/v1/volumes/gone", "")

	// An older version would ignore the volume, and the site write to nowhere.
	n, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.Features = storedFeatures(proto.NodeFeatures)
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	s.volume(200, "a", "GET", "/v1/volumes/site", "")
	if err := st.DeleteSandbox(t.Context(), s.volume(200, "a", "GET", "/v1/volumes/site", "").SandboxID); err != nil {
		t.Fatal(err)
	}
	s.refused(409, proto.CodeNotSupported, "a", "POST", "/v1/sandboxes", `{"volumes":[{"volume":"site","path":"/data"}]}`)
}

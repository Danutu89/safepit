package gateway

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// serviceNode notes what the gateway says about host services.
type serviceNode struct {
	mu      sync.Mutex
	tables  []proto.HostServiceTable
	created []proto.NodeCreateRequest
}

func (n *serviceNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "PUT /internal/v1/host-services":
		var t proto.HostServiceTable
		_ = json.NewDecoder(r.Body).Decode(&t)
		n.tables = append(n.tables, t)
		w.WriteHeader(http.StatusNoContent)
	case "POST /internal/v1/sandboxes":
		var req proto.NodeCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n.created = append(n.created, req)
		writeJSON(w, http.StatusCreated, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (n *serviceNode) last(t *testing.T) proto.HostServiceTable {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.tables) == 0 {
		t.Fatal("the node was told nothing")
	}
	return n.tables[len(n.tables)-1]
}

func hostServiceServer(t *testing.T, st store.Store, features ...string) (*testServer, *serviceNode) {
	t.Helper()
	s := newTestServer(t, st, nil)
	s.addAdmin()
	n := &serviceNode{}
	s.addNode(n)
	row, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	row.Features = storedFeatures(features)
	if err := st.UpsertNode(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	return s, n
}

func TestAdminHostServices(t *testing.T) {
	s, n := hostServiceServer(t, store.NewMemory(), proto.NodeFeatures...)
	if info := admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", ""); !slices.Contains(info.Features, "host_services") {
		t.Errorf("%v", info.Features)
	}
	if l := admIn[[]proto.HostService](s, 200, "GET", "/admin/v1/host-services", ""); len(l) != 0 {
		t.Errorf("%+v", l)
	}
	const path = "/admin/v1/host-services/mysql"
	h := admIn[proto.HostService](s, 201, "PUT", path, `{"socket":"/run/my.sock","owners":["b","a","b"]}`)
	if h.Name != "mysql" || h.Socket != "/run/my.sock" || !reflect.DeepEqual(h.Owners, []string{"a", "b"}) || h.CreatedAt.IsZero() ||
		h.MaxConnections != proto.DefaultServiceConns || h.MaxConnectionsPerOwner != proto.DefaultServiceOwnerConns {
		t.Errorf("%+v", h)
	}
	// The node has it when the answer is there.
	first := n.last(t)
	if first.Socket("a", "mysql") != "/run/my.sock" || first.Socket("c", "mysql") != "" {
		t.Errorf("%+v", first)
	}
	h2 := admIn[proto.HostService](s, 200, "PUT", path, `{"socket":"/run/2.sock","owners":["*"],"max_connections":0,"max_connections_per_owner":7}`)
	if got := n.last(t).For("c", "mysql"); got.MaxConnections != 0 || got.MaxConnectionsPerOwner != 7 {
		t.Errorf("the node got %+v", got)
	}
	if !h2.CreatedAt.Equal(h.CreatedAt) || n.last(t).Rev <= first.Rev || n.last(t).Socket("c", "mysql") != "/run/2.sock" {
		t.Errorf("%+v, %+v", h2, n.last(t))
	}
	if got := admIn[proto.HostService](s, 200, "GET", path, ""); !reflect.DeepEqual(got, h2) {
		t.Errorf("%+v, want %+v", got, h2)
	}
	for _, bad := range []string{`{}`, `{"socket":"/run/a"}`, `{"socket":"run/a","owners":[]}`, `{"socket":"/run/../a","owners":[]}`, `{"socket":"@a","owners":[]}`,
		`{"socket":"/run/a","owners":[""]}`, `{"socket":"/run/a","owners":[],"path":"/a"}`,
		`{"socket":"/run/a","owners":[],"max_connections":-1}`, `{"socket":"/run/a","owners":[],"max_connections_per_owner":100001}`} {
		s.admCode(400, "invalid_request", "PUT", path, bad)
	}
	s.admCode(400, "invalid_request", "PUT", "/admin/v1/host-services/My%2Fsql", `{"socket":"/run/a","owners":[]}`)
	admIn[struct{}](s, 204, "DELETE", path, "")
	if n.last(t).Socket("a", "mysql") != "" {
		t.Error("the node still has it")
	}
	s.admCode(404, "not_found", "DELETE", path, "")
	s.admCode(404, "not_found", "GET", path, "")
}

func TestCreateWithServices(t *testing.T) {
	st := store.NewMemory()
	s, n := hostServiceServer(t, st, proto.NodeFeatures...)
	for name, body := range map[string]string{"mysql": `{"socket":"/run/my.sock","owners":["a"]}`, "redis": `{"socket":"/run/redis.sock","owners":["*"]}`, "off": `{"socket":"/run/off.sock","owners":[]}`} {
		admIn[proto.HostService](s, 201, "PUT", "/admin/v1/host-services/"+name, body)
	}
	const both = `{"services":[{"name":"mysql","path":"/run/mysql.sock","tcp_port":3306},{"name":"redis","path":"/run/r.sock"}]}`
	rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", both)
	var sb proto.Sandbox
	if err := json.Unmarshal(rec.Body.Bytes(), &sb); rec.Code != 201 || err != nil || len(sb.Services) != 2 || sb.Services[0].TCPPort != 3306 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "/run/my.sock") {
		t.Error("the answer says where the socket is on the server")
	}
	req := n.created[0]
	if req.Services == nil || req.Services.Owner != "a" || len(req.Services.Services) != 2 || req.Services.Table.Socket("a", "mysql") != "/run/my.sock" {
		t.Errorf("the node got %+v", req.Services)
	}
	// One answer for what is of others and what there isn't.
	var said []string
	for _, name := range []string{"mysql", "nothing", "off"} {
		rec := s.call(t.Context(), "b", "POST", "/v1/sandboxes", `{"services":[{"name":"`+name+`","path":"/run/x.sock"}]}`)
		var e apiErrorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &e); rec.Code != 403 || err != nil || e.Code != proto.CodeServiceNotAllowed {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		said = append(said, strings.ReplaceAll(e.Error, name, "?"))
	}
	if len(slices.Compact(said)) != 1 {
		t.Errorf("%q", said)
	}
	s.refused(400, "invalid_request", "a", "POST", "/v1/sandboxes", `{"services":[{"name":"mysql","path":"mysql.sock"}]}`)
	s.refused(400, "invalid_request", "a", "POST", "/v1/sandboxes", `{"services":[{"name":"mysql","path":"/a","socket":"/run/docker.sock"}]}`)

	// A restricted key has none.
	if err := st.SetAPIKeyPolicy(t.Context(), s.keyID("a"), `{"max_concurrent":9}`); err != nil {
		t.Fatal(err)
	}
	s.refused(403, proto.CodeServiceNotAllowed, "a", "POST", "/v1/sandboxes", both)
	if len(n.created) != 1 {
		t.Errorf("%d were started", len(n.created))
	}
}

// A node from before services would start the sandbox and leave them out.
func TestServicesNeedANewNode(t *testing.T) {
	s, n := hostServiceServer(t, store.NewMemory(), proto.NodeFeatureStates)
	admIn[proto.HostService](s, 201, "PUT", "/admin/v1/host-services/db", `{"socket":"/run/db.sock","owners":["*"]}`)
	if len(n.tables) != 0 {
		t.Error("an old node was told")
	}
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{"services":[{"name":"db","path":"/run/db.sock"}]}`)
	s.make("a", `{}`)
}

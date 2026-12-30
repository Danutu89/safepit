package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"encoding/json"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// ingressNode has sockets in a directory that the test can change.
type ingressNode struct {
	*ownerNode
	dir     atomic.Value // string; "" is a node that forgets to say
	asked   atomic.Pointer[proto.IngressRequest]
	deleted atomic.Int32
}

func (n *ingressNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes"), "/")
	view := func(id string, port int) proto.NodeSandbox {
		ns := proto.NodeSandbox{ID: id, State: proto.StateRunning, Runtime: "local"}
		if dir := n.dir.Load().(string); dir != "" && port != 0 {
			ns.Ingress = &proto.Ingress{Port: port, Socket: dir + "/" + id + ".sock"}
		}
		return ns
	}
	switch {
	case r.Method == http.MethodPost && id == "":
		var req proto.NodeCreateRequest
		json.NewDecoder(r.Body).Decode(&req)
		n.asked.Store(req.Ingress)
		port := 0
		if req.Ingress != nil {
			port = req.Ingress.Port
		}
		writeJSON(w, http.StatusOK, view(req.ID, port))
	case r.Method == http.MethodGet && id != "" && !strings.Contains(id, "/"):
		writeJSON(w, http.StatusOK, view(id, 8080))
	case r.Method == http.MethodDelete && id != "":
		n.deleted.Add(1)
		w.WriteHeader(http.StatusNoContent)
	default:
		n.ownerNode.ServeHTTP(w, r)
	}
}

func ingressServer(t *testing.T) (*testServer, *ingressNode, store.Store) {
	st := store.NewMemory()
	s, inner := ownerServer(t, st, false, nil)
	n := &ingressNode{ownerNode: inner}
	n.dir.Store("/srv/in")
	ts := httptest.NewServer(n)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	return s, n, st
}

func TestIngressIsOnRecord(t *testing.T) {
	s, n, st := ingressServer(t)
	var sb proto.Sandbox
	readJSON(t, s.want(201, "a", "POST", "/v1/sandboxes", `{"ingress":{"port":8080}}`), &sb)
	wantAt := func(what string, in *proto.Ingress, dir string) {
		t.Helper()
		if in == nil || in.Port != 8080 || in.Socket != dir+"/"+sb.ID+".sock" {
			t.Fatalf("%s: %+v", what, in)
		}
	}
	wantAt("create", sb.Ingress, "/srv/in")
	if in := n.asked.Load(); in == nil || in.Port != 8080 {
		t.Fatalf("the node was asked for %+v", in)
	}
	listed := func() *proto.Ingress {
		var list []proto.Sandbox
		readJSON(t, s.want(200, "a", "GET", "/v1/sandboxes", ""), &list)
		return list[0].Ingress
	}
	wantAt("list", listed(), "/srv/in")

	// Its operator moved them.
	n.dir.Store("/run/in")
	var got proto.Sandbox
	readJSON(t, s.want(200, "a", "GET", "/v1/sandboxes/"+sb.ID, ""), &got)
	wantAt("get", got.Ingress, "/run/in")
	wantAt("list after that", listed(), "/run/in")

	row, err := st.GetSandbox(t.Context(), sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State = proto.StateLost; ingressOf(row) != nil {
		t.Error("a lost sandbox still shows a socket")
	}
}

func TestIngressRefusals(t *testing.T) {
	s, n, st := ingressServer(t)
	for _, body := range []string{`{"ingress":{}}`, `{"ingress":{"port":0}}`, `{"ingress":{"port":65536}}`, `{"ingress":{"port":-1}}`, `{"ingress":{"port":80,"socket":"/x"}}`, `{"ingress":8080}`} {
		s.want(400, "a", "POST", "/v1/sandboxes", body)
	}
	if n.asked.Load() != nil {
		t.Error("the node was asked")
	}
	// A node that doesn't do it after all: there is no sandbox without what was
	// asked for.
	n.dir.Store("")
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{"ingress":{"port":80}}`)
	until(t, "its sandbox is deleted", func() bool { return n.deleted.Load() == 1 })
	n.dir.Store("/srv/in")
	row, _ := st.GetNode(t.Context(), "n1")
	row.Features = storedFeatures([]string{proto.NodeFeatureStates, proto.NodeFeatureRun})
	st.UpsertNode(t.Context(), row)
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{"ingress":{"port":80}}`)
	s.want(201, "a", "POST", "/v1/sandboxes", `{}`)
}

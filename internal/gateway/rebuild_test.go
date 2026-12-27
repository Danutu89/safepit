package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestRebuildGoesToTheNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	var got proto.RebuildRequest
	running := &proto.Rebuild{State: proto.RebuildRunning, Step: "copying the files", CopiedBytes: 7}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.URL.Path != "/internal/v1/sandboxes/sb1/rebuild" {
				t.Errorf("called %s", r.URL.Path)
			}
			got = proto.RebuildRequest{}
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Error(err)
			}
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: "sb1", State: proto.StateRunning, Rebuild: running})
	}))
	s.addSandbox("sb1", "a")

	for body, keep := range map[string][]string{"": nil, `{}`: nil, `{"keep":["/var/lib/postgresql"]}`: {"/var/lib/postgresql"}} {
		var sb proto.Sandbox
		if err := json.Unmarshal([]byte(s.want(http.StatusAccepted, "a", "POST", "/v1/sandboxes/sb1/rebuild", body)), &sb); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Keep, keep) || sb.ID != "sb1" || sb.Rebuild == nil || *sb.Rebuild != *running {
			t.Errorf("body %q: the node got %v, the client %+v", body, got.Keep, sb)
		}
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/sb1", "")), &sb); err != nil {
		t.Fatal(err)
	}
	if sb.Rebuild == nil || *sb.Rebuild != *running {
		t.Errorf("a GET says %+v", sb.Rebuild)
	}
	s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes/sb1/rebuild", `{"keep":7}`)
	s.want(http.StatusNotFound, "a", "POST", "/v1/sandboxes/sb2/rebuild", "")
}

// A node from before rebuilds has no such route.
func TestRebuildOnAnOldNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	s.want(http.StatusConflict, "a", "POST", "/v1/sandboxes/sb1/rebuild", "")
}

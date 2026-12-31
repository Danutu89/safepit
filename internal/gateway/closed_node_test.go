package gateway

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A node that has not passed its entry test is there, and gets nothing until it
// says that it did.
func TestClosedNode(t *testing.T) {
	s, _, _, token := ownServer(t, store.NewMemory())
	features, _ := json.Marshal(proto.NodeFeatures)
	beat := func(more string) {
		t.Helper()
		// 200: a node that can put all to sleep is told each time whether to.
		if rec := s.nodeCall("POST", "mine/heartbeat", token, `{"features":`+string(features)+more+`}`, ""); rec.Code != 200 && rec.Code != 204 {
			t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body)
		}
	}
	state := func(want string) {
		t.Helper()
		if n := admIn[proto.AdminNode](s, 200, "GET", "/admin/v1/owners/a/nodes/mine", ""); n.State != want || n.Cordoned {
			t.Fatalf("%s, cordoned %v; want %s", n.State, n.Cordoned, want)
		}
	}
	on := func(want string) {
		t.Helper()
		if got := s.nodeOfSandbox(s.make("a", `{}`)); got != want {
			t.Fatalf("on %s, want %s", got, want)
		}
	}
	beat(`,"closed":true`)
	state(proto.NodeClosed)
	// The owner works on the nodes of the server until its own is ready.
	on("n1")
	s.want(503, "a", "POST", "/v1/sandboxes", `{"placement":"own"}`)
	// One that stops says that first.
	beat(`,"closed":true,"draining":true`)
	state(proto.NodeDraining)
	beat("")
	state(proto.NodeReady)
	on("mine")
	// Uncordoning is not a way around the test.
	beat(`,"closed":true`)
	admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/owners/a/nodes/mine", `{"cordoned":false}`)
	state(proto.NodeClosed)

	// From its very first word: no sandbox gets there before the first heartbeat.
	made := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/owners/b/join-tokens", `{"max_uses":1}`)
	if rec := s.nodeCall("POST", "register", made.Token, `{"id":"fresh","runtime":"local","closed":true}`, ""); rec.Code != 200 {
		t.Fatalf("join: %d %s", rec.Code, rec.Body)
	}
	n, err := s.cfg.Store.GetNode(t.Context(), "fresh")
	if err != nil || n.State != proto.NodeClosed || nodeState(n, time.Now()) != "cordoned" {
		t.Fatalf("%+v %v", n, err)
	}
	if _, err := Pick([]store.Node{n}, placing{on: "b"}, nil, nil, time.Now()); err == nil {
		t.Error("a closed node was chosen")
	}
	if takesNew(n) || !takesNew(store.Node{State: "ready"}) {
		t.Error("a fork goes to a closed node")
	}
}

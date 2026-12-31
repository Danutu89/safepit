package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// builtOn has this server be of that day.
func builtOn(t *testing.T, day string) {
	t.Helper()
	at, err := time.Parse(time.DateOnly, day)
	if day != "" && err != nil {
		t.Fatal(err)
	}
	was := serverBuilt
	serverBuilt = func() time.Time { return at }
	t.Cleanup(func() { serverBuilt = was })
}

func TestTooOld(t *testing.T) {
	for _, c := range []struct {
		server, node string
		old          bool
	}{
		{"2027-08-15", "2027-08-15T00:00:00Z", false},
		{"2027-08-15", "2027-02-15T00:00:00Z", false},
		{"2027-08-15", "2027-02-14T23:59:59Z", true},
		{"2027-08-15", "2029-01-01T00:00:00Z", false}, // the server is the older one
		{"2027-06-30", "", false},                     // from before nodes said it
		{"2027-07-02", "", true},
		{"2027-07-02", "yesterday", true},
		{"", "2001-01-01T00:00:00Z", false}, // this server doesn't know its own
		{"", "", false},
	} {
		builtOn(t, c.server)
		if got := TooOld(store.Node{Built: c.node}); got != c.old {
			t.Errorf("a node of %q at a server of %q: %v", c.node, c.server, got)
		}
	}
	for in, want := range map[string]string{"2027-02-15T02:00:00+02:00": "2027-02-15T00:00:00Z", "": "", "soon": "", "0001-01-01T00:00:00Z": ""} {
		if got := storedBuilt(in); got != want {
			t.Errorf("%q is stored as %q", in, got)
		}
	}
}

// heartbeats sends a heartbeat of a node of this version, with more in it.
func (s *testServer) heartbeats(id, tok string, hb proto.HeartbeatRequest) proto.HeartbeatResponse {
	s.t.Helper()
	hb.Features = append(hb.Features, proto.NodeFeatures...)
	b, _ := json.Marshal(hb)
	rec := s.nodeCall("POST", id+"/heartbeat", tok, string(b), "")
	if rec.Code != 200 {
		s.t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body)
	}
	return decode[proto.HeartbeatResponse](s.t, rec.Body.String())
}

// A node that is too old gets nothing new, and what it has goes on. The owner
// doesn't get to the nodes of the server for it, and reads why.
func TestOldNodeGetsNothingNew(t *testing.T) {
	builtOn(t, "2027-12-01")
	s, _, _, tok := ownServer(t, store.NewMemory())
	node := func() proto.AdminNode {
		return admIn[proto.AdminNode](s, 200, "GET", "/admin/v1/owners/a/nodes/mine", "")
	}
	s.heartbeats("mine", tok, proto.HeartbeatRequest{Built: "2027-11-01T10:00:00Z"})
	if n := node(); n.TooOld || !n.Built.Equal(time.Date(2027, 11, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v", n)
	}
	id := s.make("a", `{}`)
	s.heartbeats("mine", tok, proto.HeartbeatRequest{Built: "2027-05-01T10:00:00Z"})
	if n := node(); !n.TooOld || n.State != proto.NodeReady || n.Cordoned {
		t.Errorf("%+v", n)
	}
	for _, body := range []string{`{}`, `{"placement":"own"}`} {
		if got := s.want(503, "a", "POST", "/v1/sandboxes", body); !strings.Contains(got, "too old") || !strings.Contains(got, "mine") {
			t.Errorf("%s: %s", body, got)
		}
	}
	s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
	s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
	s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"s"}`)
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")

	// Those of others don't care, and an upgrade is all it takes.
	if sb := decode[proto.Sandbox](t, s.want(503, "b", "POST", "/v1/sandboxes", `{}`)); sb.ID != "" {
		t.Errorf("%+v", sb) // n1 is of a day without dates
	}
	n1, err := s.cfg.Store.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	n1.Built = "2027-12-01T00:00:00Z"
	if err := s.cfg.Store.UpsertNode(t.Context(), n1); err != nil {
		t.Fatal(err)
	}
	s.make("b", `{}`)
	s.heartbeats("mine", tok, proto.HeartbeatRequest{Built: "2027-12-01T00:00:00Z"})
	s.make("a", `{}`)
}

// All sandboxes of a node sleep: the wish goes out with a heartbeat, and what
// the node says of it is shown.
func TestNodeSleepAll(t *testing.T) {
	s, _, _, tok := ownServer(t, store.NewMemory())
	const path = "/admin/v1/owners/a/nodes/mine"
	node := func(code int, method, path string) *proto.NodeSleep {
		t.Helper()
		return admIn[proto.AdminNode](s, code, method, path, "").Sleep
	}
	if r := s.heartbeats("mine", tok, proto.HeartbeatRequest{}).SleepAll; r == nil || *r != "" {
		t.Fatalf("%v", r)
	}
	if z := node(202, "POST", path+"/sleep"); z == nil || z.State != proto.NodeSleepAsked || time.Until(z.Until) < 50*time.Minute {
		t.Fatalf("%+v", z)
	}
	if got := s.want(503, "a", "POST", "/v1/sandboxes", `{}`); !strings.Contains(got, "restart of mine") {
		t.Error(got)
	}
	r := s.heartbeats("mine", tok, proto.HeartbeatRequest{}).SleepAll
	if r == nil || *r == "" {
		t.Fatal("the node doesn't hear of it")
	}
	node(202, "POST", path+"/sleep") // again: it is the same one
	many := make([]string, 1000)
	for i := range many {
		many[i] = fmt.Sprint("sb", i)
	}
	if again := s.heartbeats("mine", tok, proto.HeartbeatRequest{SleepAll: &proto.NodeSleepAll{ID: *r, Left: 1000, Waiting: many}}).SleepAll; again == nil || *again != *r {
		t.Errorf("%v, it was %v", again, *r)
	}
	if z := node(200, "GET", path); z.State != proto.NodeSleepGoing || z.Left != 1000 || len(z.Waiting) != 20 {
		t.Errorf("%+v", z)
	}
	s.heartbeats("mine", tok, proto.HeartbeatRequest{SleepAll: &proto.NodeSleepAll{ID: "another", Left: 7}})
	s.heartbeats("mine", tok, proto.HeartbeatRequest{SleepAll: &proto.NodeSleepAll{ID: *r}})
	if z := node(200, "GET", path); z.State != proto.NodeSleepAsleep || z.Left != 0 {
		t.Errorf("%+v", z)
	}

	// It has restarted: it knows of nothing.
	if r := s.heartbeats("mine", tok, proto.HeartbeatRequest{}).SleepAll; r == nil || *r != "" {
		t.Errorf("after its restart: %v", r)
	}
	if z := node(200, "GET", path); z != nil {
		t.Errorf("%+v", z)
	}
	s.make("a", `{}`)

	// Taken back, refused, and forgotten.
	node(202, "POST", path+"/sleep")
	if z := node(200, "DELETE", path+"/sleep"); z != nil {
		t.Errorf("%+v", z)
	}
	s.make("a", `{}`)
	node(202, "POST", path+"/sleep")
	r = s.heartbeats("mine", tok, proto.HeartbeatRequest{}).SleepAll
	s.heartbeats("mine", tok, proto.HeartbeatRequest{SleepAll: &proto.NodeSleepAll{ID: *r, Error: "no\x00 disk"}})
	if z := node(200, "GET", path); z.State != proto.NodeSleepRefused || z.Error != "no disk" {
		t.Errorf("%+v", z)
	}
	s.make("a", `{}`)
	if z := node(202, "POST", path+"/sleep"); z.State != proto.NodeSleepAsked {
		t.Errorf("asked again after a refusal: %+v", z)
	}
	n, _ := s.cfg.Store.GetNode(t.Context(), "mine")
	late := nodeSleep{ID: "zz_old", AskedAt: time.Now().Add(-SleepFor)}.String()
	if ok, err := s.cfg.Store.SwapNodeSleep(t.Context(), "mine", n.Sleep, late); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s.make("a", `{}`)
	if r := s.heartbeats("mine", tok, proto.HeartbeatRequest{}).SleepAll; r == nil || *r != "" {
		t.Errorf("after an hour: %v", r)
	}

	// Not that of somebody else, an older one, or one that is away.
	admIn[apiErrorBody](s, 404, "POST", "/admin/v1/owners/b/nodes/mine/sleep", "")
	admIn[apiErrorBody](s, 404, "POST", "/admin/v1/nodes/none/sleep", "")
	admIn[apiErrorBody](s, 404, "DELETE", "/admin/v1/nodes/none/sleep", "")
	if rec := s.nodeCall("POST", "mine/heartbeat", tok, `{"features":["states"]}`, ""); rec.Code >= 300 || strings.Contains(rec.Body.String(), "sleep_all") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	s.admCode(409, proto.CodeNodeTooOld, "POST", path+"/sleep", "")
	n, _ = s.cfg.Store.GetNode(t.Context(), "mine")
	n.LastHeartbeat, n.Features = time.Now().Add(-time.Hour), storedFeatures(proto.NodeFeatures)
	if err := s.cfg.Store.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	admIn[apiErrorBody](s, 409, "POST", path+"/sleep", "")
}

package gateway

import (
	"encoding/json"
	"errors"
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

// The server says its own date, so that a client warns before a node is too
// old; one that doesn't know it says nothing, and refuses no node for its age.
func TestAdminInfoBuilt(t *testing.T) {
	s, _, _, _ := ownServer(t, store.NewMemory())
	builtOn(t, "2027-08-15")
	if info := admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", ""); !info.Built.Equal(time.Date(2027, 8, 15, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v", info)
	}
	builtOn(t, "")
	if raw := admIn[json.RawMessage](s, 200, "GET", "/admin/v1", ""); strings.Contains(string(raw), `"built"`) {
		t.Errorf("without a date: %s", raw)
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

// The rule about versions comes on top of the one about pools, and neither
// stands in for the other.
func TestOldNodesAndPools(t *testing.T) {
	builtOn(t, "2027-12-01")
	dated := func(day string) func(*store.Node, *proto.NodeResources) {
		return func(n *store.Node, _ *proto.NodeResources) { n.Built = day + "T00:00:00Z" }
	}
	vm, vmOld := sized("vm", 16, 8, labeled("kind=vm"), dated("2027-11-01")), sized("vmOld", 256, 64, labeled("kind=vm"), dated("2027-01-01"))
	metal, metalOld := sized("metal", 256, 64, labeled("kind=metal"), dated("2027-11-01")), sized("metalOld", 256, 64, labeled("kind=metal"), dated("2027-01-01"))
	asleep := vm
	asleep.ID, asleep.Sleep = "asleep", nodeSleep{ID: "zz_1", AskedAt: time.Now()}.String()
	kind := []proto.NodeLabels{{"kind": "vm"}}
	only, first := placing{pools: &proto.OwnerPools{Allow: kind}}, placing{pools: &proto.OwnerPools{Prefer: kind}}
	for name, c := range map[string]struct {
		nodes []store.Node
		w     placing
		want  string // "" = no node
	}{
		"the one that is neither":           {nodes: []store.Node{vmOld, metal, metalOld, asleep, vm}, w: only, want: "vm"},
		"too old, or in another pool":       {nodes: []store.Node{vmOld, metal}, w: only},
		"both at once":                      {nodes: []store.Node{metalOld}, w: only},
		"asleep, or in another pool":        {nodes: []store.Node{asleep, metal}, w: only},
		"a preferred pool that is too old":  {nodes: []store.Node{vmOld, metal}, w: first, want: "metal"},
		"no rule: only the version counts":  {nodes: []store.Node{vmOld, metal, metalOld}, want: "metal"},
		"too old, or what is being emptied": {nodes: []store.Node{vmOld, metal}, w: placing{avoid: proto.NodeLabels{"kind": "metal"}}},
		"neither old nor what gets emptied": {nodes: []store.Node{vmOld, metal, vm}, w: placing{avoid: proto.NodeLabels{"kind": "metal"}}, want: "vm"},
		"a refusal leaves only an old one":  {nodes: []store.Node{vmOld, vm}, w: placing{pools: only.pools, not: map[string]bool{"vm": true}}},
	} {
		c.w.room = proto.Room{MemoryMiB: 1 << 10, VCPUs: 1}
		n, err := Pick(c.nodes, c.w, nil, nil, time.Now())
		if n.ID != c.want || (c.want == "") != errors.Is(err, ErrNoCapacity) {
			t.Errorf("%s: %q %v, want %q", name, n.ID, err, c.want)
		}
	}

	// All ways to a new sandbox, and what the client reads.
	s, _, _ := poolServer(t)
	age := func(id, day string) { s.changeNode(id, func(n *store.Node) { n.Built = day + "T00:00:00Z" }) }
	age("vm", "2027-11-01")
	age("metal", "2027-11-01")
	s.setOwner("a", `{"pools":{"allow":[{"kind":"vm"}]}}`)
	id := s.make("a", `{}`)
	if got := s.nodeOfSandbox(id); got != "vm" {
		t.Fatalf("on %s", got)
	}
	age("vm", "2027-01-01")
	e := s.refused(503, "unavailable", "a", "POST", "/v1/sandboxes", `{}`)
	if !strings.Contains(e.Error, "that this owner may use") || !strings.Contains(e.Error, "too old") || containsAny(e.Error, "vm", "metal") {
		t.Errorf("%+v", e)
	}
	s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":2,"elsewhere":"allow"}`)
	if got := s.nodeOfSandbox(s.make("b", `{}`)); got != "metal" { // without a rule
		t.Errorf("that of b is on %s", got)
	}
	// An old one that a may not use anyway isn't why.
	age("vm", "2027-11-01")
	age("metal", "2027-01-01")
	s.changeNode("vm", func(n *store.Node) { n.Capacity = 1 })
	if e := s.refused(503, "unavailable", "a", "POST", "/v1/sandboxes", `{}`); strings.Contains(e.Error, "too old") {
		t.Errorf("%+v", e)
	}
}

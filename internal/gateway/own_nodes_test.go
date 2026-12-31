package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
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

// machine is a node that keeps all that it was sent. With lies it says that it
// shares our snapshot store, and other things that can't be.
type machine struct {
	*snapNode
	url  string
	lies bool

	mu     sync.Mutex
	saw    strings.Builder
	guards map[string]proto.NodeGuard
}

func (m *machine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(b))
	m.mu.Lock()
	m.saw.WriteString(r.Method + " " + r.URL.String() + " " + string(b) + "\n")
	m.mu.Unlock()
	id, op, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes/"), "/")
	saved := proto.NodeSnapshot{Runtime: "local", RootOnly: true, VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096, SizeBytes: 1}
	if m.lies {
		saved.Shared, saved.SizeBytes = true, math.MaxInt64
	}
	switch {
	case op == "guard":
		var g proto.NodeGuard
		json.Unmarshal(b, &g)
		m.mu.Lock()
		m.guards[id] = g
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id})
	case op == "save", strings.HasSuffix(r.URL.Path, "/import"):
		writeJSON(w, http.StatusOK, saved)
	case r.URL.Path == "/internal/v1/info":
		writeJSON(w, http.StatusOK, map[string]any{"templates": []string{"base"}})
	case op == "snapshot":
		writeJSON(w, http.StatusOK, proto.NodeSnapshotResponse{ManifestPrefix: "p", VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096})
	default:
		if r.URL.Path == "/internal/v1/sandboxes/restore" {
			var req proto.NodeRestoreRequest
			json.Unmarshal(b, &req)
			writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID, State: proto.StateRunning, Runtime: "local"})
			return
		}
		m.snapNode.ServeHTTP(w, r)
	}
}

func (m *machine) heard() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saw.String()
}

func (m *machine) guard(id string) (proto.NodeGuard, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.guards[id]
	return g, ok
}

func (s *testServer) machine(id, token string, lies bool) *machine {
	s.t.Helper()
	m := &machine{snapNode: &snapNode{snapshots: map[string]bool{}, sandboxes: map[string]bool{}}, lies: lies, guards: map[string]proto.NodeGuard{}}
	ts := httptest.NewServer(m)
	s.t.Cleanup(ts.Close)
	m.url = ts.URL
	s.nodes.put(newNodeConn(id, token, ts.URL))
	return m
}

// joinOwn joins a node of owner as a node does, and returns its token. What it
// says of itself is everything that a node can.
func (s *testServer) joinOwn(owner, id string) string {
	s.t.Helper()
	made := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/owners/"+owner+"/join-tokens", `{"max_uses":1}`)
	if made.OwnerID != owner {
		s.t.Fatalf("%+v", made)
	}
	features, _ := json.Marshal(proto.NodeFeatures)
	rec := s.nodeCall("POST", "register", made.Token, `{"id":"`+id+`","runtime":"local","snapshots_shared":true,"features":`+string(features)+`}`, "")
	if rec.Code != 200 {
		s.t.Fatalf("join: %d %s", rec.Code, rec.Body)
	}
	return decode[proto.RegisterNodeResponse](s.t, rec.Body.String()).NodeToken
}

// ownServer has the node n1 of the server, which shares its snapshots, and mine
// of the owner a, which says that it does.
func ownServer(t *testing.T, st store.Store) (s *testServer, shared, mine *machine, token string) {
	t.Helper()
	s = newTestServer(t, st, func(c *Config) {
		c.QueuePoll, c.OwnerCheck, c.JoinToken = 10*time.Millisecond, 20*time.Millisecond, "join"
	})
	s.addAdmin()
	if err := st.UpsertNode(t.Context(), store.Node{ID: "n1", Runtime: "local", State: "ready", SnapshotsShared: true, TokenHash: store.HashKey("tok"),
		Features: storedFeatures(proto.NodeFeatures), LastHeartbeat: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	shared = s.machine("n1", "tok", false)
	token = s.joinOwn("a", "mine")
	return s, shared, s.machine("mine", token, true), token
}

func (s *testServer) nodeOfSandbox(id string) string {
	s.t.Helper()
	sb, err := s.cfg.Store.GetSandbox(s.t.Context(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return sb.NodeID
}

func (s *testServer) changeNode(id string, change func(*store.Node)) {
	s.t.Helper()
	n, err := s.cfg.Store.GetNode(s.t.Context(), id)
	if err == nil {
		change(&n)
		err = s.cfg.Store.UpsertNode(s.t.Context(), n)
	}
	if err != nil {
		s.t.Fatal(err)
	}
}

// Whatever b does, the node of a doesn't hear of it, although it is the least
// busy one and says that it has our snapshots.
func TestOwnNodeHearsNothingOfOthers(t *testing.T) {
	s, _, mine, _ := ownServer(t, store.NewMemory())
	// So an older server beside this one writes it.
	s.changeNode("mine", func(n *store.Node) { n.SnapshotsShared = true })
	const secret = "only-for-b"
	body := `{"env":{"KEY":"` + secret + `"}}`
	first := s.make("b", body)
	for range 3 {
		s.make("b", body)
	}
	s.want(201, "b", "POST", "/v1/sandboxes/"+first+"/fork", `{}`)
	s.want(201, "b", "POST", "/v1/sandboxes/"+first+"/fork", `{"count":3,"elsewhere":"allow"}`)
	sn := s.save("b", first, "base")
	s.make("b", `{"snapshot":"base"}`)
	s.want(202, "b", "POST", "/v1/snapshots/import", `{"image":"alpine:3","name":"img"}`)
	until(t, "the import", func() bool {
		return decode[proto.Snapshot](t, s.want(200, "b", "GET", "/v1/snapshots/img", "")).State == proto.SnapshotReady
	})
	s.want(200, "b", "GET", "/v1/templates", "")

	// Its own node is full, takes nothing, or is gone: still not there.
	s.changeNode("n1", func(n *store.Node) { n.Capacity = 1 })
	s.want(503, "b", "POST", "/v1/sandboxes", body)
	s.want(503, "b", "POST", "/v1/sandboxes", `{"snapshot":"base"}`)
	s.want(409, "b", "POST", "/v1/sandboxes/"+first+"/fork", `{}`)
	s.want(409, "b", "POST", "/v1/sandboxes/"+first+"/fork", `{"count":3,"elsewhere":"allow"}`)
	s.want(503, "b", "POST", "/v1/snapshots/import", `{"image":"alpine:3","name":"img2"}`)
	s.changeNode("n1", func(n *store.Node) { n.Capacity = 0 })
	for _, p := range []string{"own", "shared"} {
		code := map[string]int{"own": 409, "shared": 201}[p]
		s.want(code, "b", "POST", "/v1/sandboxes", `{"placement":"`+p+`"}`)
	}

	// From the queue.
	s.setOwner("b", `{"limits":{"max_sandboxes":1}}`)
	sb := decode[proto.Sandbox](t, s.want(201, "b", "POST", "/v1/sandboxes", `{"queue_sec":60}`))
	s.setOwner("b", `{"limits":{"max_sandboxes":100}}`)
	until(t, "the queued one", func() bool {
		return decode[proto.Sandbox](t, s.want(200, "b", "GET", "/v1/sandboxes/"+sb.ID, "")).State == proto.StateRunning
	})

	list, err := s.cfg.Store.ListSandboxes(t.Context(), "b")
	if err != nil || len(list) < 10 {
		t.Fatalf("%d %v", len(list), err)
	}
	for _, sb := range list {
		if sb.NodeID != "n1" {
			t.Errorf("%s is on %s", sb.ID, sb.NodeID)
		}
	}
	if got := mine.heard(); got != "" {
		t.Errorf("the node of a heard\n%s", got)
	}

	// With one of its own there, to see that it hears of that.
	id := s.make("a", body)
	if got := mine.heard(); !strings.Contains(got, id) || !strings.Contains(got, secret) || strings.Contains(got, sn.ID) {
		t.Errorf("the node of a heard\n%s", got)
	}
}

func TestPlacement(t *testing.T) {
	s, shared, mine, _ := ownServer(t, store.NewMemory())
	s.changeNode("mine", func(n *store.Node) { n.SnapshotsShared = true })
	on := func(want, body string) string {
		t.Helper()
		id := s.make("a", body)
		if got := s.nodeOfSandbox(id); got != want {
			t.Fatalf("%s is on %s, want %s", body, got, want)
		}
		return id
	}
	own, other := on("mine", `{}`), on("n1", `{"placement":"shared"}`)
	on("mine", `{"placement":"own"}`)
	s.refused(400, "invalid_request", "a", "POST", "/v1/sandboxes", `{"placement":"mine"}`)

	// Copies stay where they are, and so do snapshots.
	for id, want := range map[string]string{own: "mine", other: "n1"} {
		for _, sb := range decode[[]proto.Sandbox](t, s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":2,"elsewhere":"allow"}`)) {
			if s.nodeOfSandbox(sb.ID) != want {
				t.Errorf("a fork from %s is on %s", want, s.nodeOfSandbox(sb.ID))
			}
		}
	}
	s.save("a", own, "there")
	s.save("a", other, "here")
	on("mine", `{"snapshot":"there"}`)
	on("mine", `{"snapshot":"there","placement":"own"}`)
	on("n1", `{"snapshot":"here"}`)
	on("n1", `{"snapshot":"here","placement":"shared"}`)
	s.refused(409, "conflict", "a", "POST", "/v1/sandboxes", `{"snapshot":"there","placement":"shared"}`)
	s.refused(409, "conflict", "a", "POST", "/v1/sandboxes", `{"snapshot":"here","placement":"own"}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+own+"/restore", `{"snapshot":"here"}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+other+"/restore", `{"snapshot":"there"}`)
	s.want(200, "a", "POST", "/v1/sandboxes/"+own+"/restore", `{"snapshot":"there"}`)
	sn, err := s.cfg.Store.GetSnapshot(t.Context(), "a", "there")
	if err != nil || sn.Shared || sn.SizeBytes != maxStoredBytes {
		t.Fatalf("a snapshot on a node of its owner: %+v %v", sn, err)
	}

	// A full one is no reason to go elsewhere, one that takes nothing neither.
	s.changeNode("mine", func(n *store.Node) { n.Capacity = 1 })
	s.want(503, "a", "POST", "/v1/sandboxes", `{}`)
	s.want(409, "a", "POST", "/v1/sandboxes/"+own+"/fork", `{"count":2,"elsewhere":"allow"}`)
	s.changeNode("mine", func(n *store.Node) { n.Capacity = 0 })
	admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/owners/a/nodes/mine", `{"cordoned":true}`)
	s.want(503, "a", "POST", "/v1/sandboxes", `{}`)
	admIn[proto.AdminNode](s, 200, "PATCH", "/admin/v1/owners/a/nodes/mine", `{"cordoned":false}`)

	// Without one that is ready it is a node of the server, but for who names one.
	s.changeNode("mine", func(n *store.Node) { n.LastHeartbeat = time.Now().Add(-time.Hour) })
	on("n1", `{}`)
	s.want(503, "a", "POST", "/v1/sandboxes", `{"placement":"own"}`)
	s.want(503, "a", "POST", "/v1/sandboxes", `{"snapshot":"there"}`)
	admIn[proto.AdminNode](s, 200, "POST", "/admin/v1/owners/a/nodes/mine/revoke?force=true", "")
	s.refused(409, "conflict", "a", "POST", "/v1/sandboxes", `{"placement":"own"}`)
	on("n1", `{}`)

	if h := shared.heard(); strings.Contains(h, own) || strings.Contains(h, sn.ID) {
		t.Errorf("a node of the server heard of what is on that of the owner:\n%s", h)
	}
	if h := mine.heard(); strings.Contains(h, other) {
		t.Errorf("the node of a heard\n%s", h)
	}
}

// What protects our machines doesn't hold on those of the owner, and doesn't
// keep an older one from being used.
func TestGuardsOnOwnNodes(t *testing.T) {
	s, shared, mine, _ := ownServer(t, store.NewMemory())
	s.setOwner("a", `{"limits":{"cpu":"shared","egress_rate":{"bytes_per_sec":100000,"burst_bytes":5},"max_run":{"start_sec":60,"most_sec":600}}}`)
	own, other := s.make("a", `{}`), s.make("a", `{"placement":"shared"}`)
	done := func(id string) bool {
		sb, err := s.cfg.Store.GetSandbox(t.Context(), id)
		return err == nil && !sb.GuardDue
	}
	until(t, "both to know", func() bool { return done(own) && done(other) })
	if g, _ := mine.guard(own); g.CPU != nil || g.Egress != nil || g.MaxRun == nil {
		t.Errorf("on the owner's: %+v", g)
	}
	if g, _ := shared.guard(other); g.CPU == nil || g.Egress == nil || g.MaxRun == nil {
		t.Errorf("on the server's: %+v", g)
	}

	older := strings.Join([]string{proto.NodeFeatureGuard, proto.NodeFeatureGuardTimes}, ",")
	for _, id := range []string{"mine", "n1"} {
		s.changeNode(id, func(n *store.Node) { n.Features = older })
	}
	id := s.make("a", `{}`)
	until(t, "the older one to know", func() bool { return done(id) })
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{"placement":"shared"}`)
}

// A node of an owner can say anything. It is believed about what runs there, and
// nothing else.
func TestHostileNode(t *testing.T) {
	st := store.NewMemory()
	s, _, mine, tok := ownServer(t, st)
	theirs, own := s.make("b", `{}`), s.make("a", `{}`)
	hour := time.Now().UTC().Truncate(time.Hour)
	beat := func(source string, totals ...proto.UsageTotal) {
		t.Helper()
		b, _ := json.Marshal(proto.HeartbeatRequest{SnapshotsShared: true, Features: proto.NodeFeatures, SandboxIDs: &[]string{own, theirs},
			Stored: map[string]int64{own: math.MaxInt64, theirs: 5}, States: map[string]string{theirs: proto.StatePaused},
			Usage: &proto.NodeUsage{Source: source, Totals: totals}})
		if rec := s.nodeCall("POST", "mine/heartbeat", tok, string(b), ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"usage_taken":true`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	all := proto.UsageTotal{Hour: hour, VCPUs: math.MaxInt32, MemoryMiB: math.MaxInt32, ActiveMs: math.MaxInt64, EgressBytesIn: math.MaxInt64, EgressBytesOut: math.MaxInt64}
	a, b, old, future := all, all, all, all
	a.SandboxID, b.SandboxID, old.SandboxID, future.SandboxID = own, theirs, own, own
	old.Hour, future.Hour = hour.Add(-90*24*time.Hour), hour.Add(48*time.Hour)
	for _, source := range []string{"x", "y", "z"} { // each could be a count of its own
		beat(source, a, b, old, future)
	}
	q := "/admin/v1/usage?from=" + hour.Format(time.RFC3339) + "&to=" + hour.Add(time.Hour).Format(time.RFC3339)
	u := admIn[proto.Usage](s, 200, "GET", q, "")
	u.Items = slices.DeleteFunc(u.Items, func(it proto.UsageItem) bool { return it.ActiveMs == 0 })
	if len(u.Items) != 1 {
		t.Fatalf("%+v", u.Items)
	}
	if it := u.Items[0]; it.OwnerID != "a" || !it.OwnNode || it.ActiveMs != 3600_000 || it.EgressBytesOut != ownUsageEgress || it.VCPUMs != 3600_000*proto.MaxVCPUs {
		t.Errorf("%+v", it)
	}

	n, err := st.GetNode(t.Context(), "mine")
	if err != nil || n.SnapshotsShared || n.OwnerID != "a" {
		t.Errorf("%+v %v", n, err)
	}
	for _, id := range []string{own, theirs} {
		if sb, err := st.GetSandbox(t.Context(), id); err != nil || sb.StoredBytes != 0 || sb.State != proto.StateRunning {
			t.Errorf("%+v %v", sb, err)
		}
	}
	events := func(id string) string {
		b, _ := json.Marshal(proto.NodeEvents{Events: []proto.NodeEvent{{ID: "evt_" + id, Type: proto.EventSandboxError, SandboxID: id, At: time.Now()}}})
		s.nodeCall("POST", "mine/events", tok, string(b), "")
		page := admIn[proto.EventPage](s, 200, "GET", "/admin/v1/events?limit=1000", "")
		out, _ := json.Marshal(page)
		return string(out)
	}
	if got := events(theirs); strings.Contains(got, "evt_"+theirs) {
		t.Errorf("it told of the sandbox of b: %s", got)
	}

	// An answer without an end costs so much and no more.
	mine.set(func(w http.ResponseWriter, r *http.Request) bool {
		io.WriteString(w, `{"id":"`)
		for chunk := bytes.Repeat([]byte("x"), 1<<20); ; {
			if _, err := w.Write(chunk); err != nil {
				return true
			}
		}
	})
	nc, _ := s.nodes.get("mine")
	var ns proto.NodeSandbox
	if err := nc.do(t.Context(), "GET", "/internal/v1/sandboxes/"+own, nil, &ns); !errors.Is(err, errNodeUnreachable) {
		t.Errorf("an answer without an end: %v", err)
	}
}

func TestAdminOwnerNodes(t *testing.T) {
	s, _, _, tok := ownServer(t, store.NewMemory())
	const path = "/admin/v1/owners/a"
	if l := admIn[[]proto.AdminNode](s, 200, "GET", path+"/nodes", ""); len(l) != 1 || l[0].ID != "mine" || l[0].OwnerID != "a" || l[0].SnapshotsShared {
		t.Fatalf("%+v", l)
	}
	if l := admIn[[]proto.AdminNode](s, 200, "GET", "/admin/v1/nodes", ""); len(l) != 2 || l[0].OwnerID != "a" || l[1].OwnerID != "" {
		t.Fatalf("%+v", l)
	}
	if l := admIn[[]proto.AdminNode](s, 200, "GET", "/admin/v1/owners/b/nodes", ""); len(l) != 0 {
		t.Fatalf("%+v", l)
	}
	admIn[proto.AdminNode](s, 200, "GET", path+"/nodes/mine", "")
	admIn[proto.AdminNode](s, 202, "POST", path+"/nodes/mine/rotate", "")
	for _, c := range []string{"GET /admin/v1/owners/b/nodes/mine", "PATCH /admin/v1/owners/b/nodes/mine", "POST /admin/v1/owners/b/nodes/mine/rotate", "POST /admin/v1/owners/b/nodes/mine/revoke",
		"GET " + path + "/nodes/n1", "POST " + path + "/nodes/n1/revoke"} {
		method, path, _ := strings.Cut(c, " ")
		s.admCode(404, "not_found", method, path, "")
	}

	a := admIn[proto.NewJoinToken](s, 201, "POST", path+"/join-tokens", `{"ttl_sec":0}`)
	b := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/owners/b/join-tokens", "")
	ours := admIn[proto.NewJoinToken](s, 201, "POST", "/admin/v1/join-tokens", "")
	if !strings.HasPrefix(a.Token, store.OwnJoinTokenPrefix) || strings.HasPrefix(ours.Token, store.OwnJoinTokenPrefix) || ours.OwnerID != "" {
		t.Fatal("an older server must not take the token of an owner for one of the server")
	}
	if l := admIn[[]proto.JoinToken](s, 200, "GET", path+"/join-tokens", ""); len(l) != 2 || l[0].OwnerID != "a" || l[1].OwnerID != "a" {
		t.Fatalf("%+v", l)
	}
	if l := admIn[[]proto.JoinToken](s, 200, "GET", "/admin/v1/join-tokens", ""); len(l) != 4 {
		t.Fatalf("%+v", l)
	}
	s.admCode(404, "not_found", "DELETE", "/admin/v1/owners/b/join-tokens/"+a.ID, "")
	s.admCode(404, "not_found", "DELETE", path+"/join-tokens/"+ours.ID, "")
	s.admCode(400, "invalid_request", "POST", "/admin/v1/owners/b%20c/join-tokens", "")

	// A node stays whose it is, also when it is gone or revoked.
	join := func(want int, token, id, more, nodeToken string) {
		t.Helper()
		if rec := s.nodeCall("POST", "register", token, `{"id":"`+id+`","runtime":"local"`+more+`}`, nodeToken); rec.Code != want {
			t.Errorf("%s joins: %d %s, want %d", id, rec.Code, rec.Body, want)
		}
	}
	try := func() {
		t.Helper()
		for _, token := range []string{b.Token, ours.Token, "join"} {
			join(409, token, "mine", "", "")
		}
		join(409, a.Token, "n1", "", "")
		join(409, b.Token, "n1", "", "")
	}
	try()
	join(400, a.Token, "far", `,"url":"http://10.0.0.1:80"`, "")
	join(400, "", "mine", `,"url":"http://10.0.0.1:80"`, tok)
	for _, id := range []string{"mine", "n1"} {
		s.changeNode(id, func(n *store.Node) { n.LastHeartbeat = time.Now().Add(-time.Hour) })
	}
	try()
	s.changeNode("n1", func(n *store.Node) { n.State = "revoked" })
	admIn[proto.AdminNode](s, 200, "POST", path+"/nodes/mine/revoke", "")
	try()
	join(200, a.Token, "mine", `,"snapshots_shared":true`, "")
	if n := admIn[proto.AdminNode](s, 200, "GET", path+"/nodes/mine", ""); n.OwnerID != "a" || n.SnapshotsShared || n.State != proto.NodeReady {
		t.Errorf("%+v", n)
	}

	for _, jt := range admIn[[]proto.JoinToken](s, 200, "GET", "/admin/v1/join-tokens", "") {
		if jt.ID == ours.ID && jt.Uses != 0 || jt.ID == b.ID && jt.Uses != 0 {
			t.Errorf("%+v: nobody joined with it", jt)
		}
	}

	// max_nodes, for a node and for a token.
	s.admCode(400, "invalid_request", "PATCH", path, `{"limits":{"max_nodes":-2}}`)
	s.setOwner("a", `{"limits":{"max_nodes":2}}`)
	join(200, a.Token, "mine2", "", "")
	rec := s.nodeCall("POST", "register", a.Token, `{"id":"mine3","runtime":"local"}`, "")
	var e apiErrorBody
	if json.Unmarshal(rec.Body.Bytes(), &e); rec.Code != 429 || e.Code != "quota_exceeded" || e.Limit == nil || *e.Limit != (proto.ErrorLimit{Name: "max_nodes", Max: 2, Used: 2}) {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	s.admCode(429, "quota_exceeded", "POST", path+"/join-tokens", "")
	uses := 0
	for _, jt := range admIn[[]proto.JoinToken](s, 200, "GET", path+"/join-tokens", "") {
		if jt.ID == a.ID {
			uses = jt.Uses
		}
	}
	if uses != 2 {
		t.Errorf("%d uses: only those that joined count", uses)
	}
	admIn[proto.AdminNode](s, 200, "POST", path+"/nodes/mine2/revoke", "")
	admIn[proto.NewJoinToken](s, 201, "POST", path+"/join-tokens", "")
	s.setOwner("b", `{"limits":{"max_nodes":0}}`)
	s.admCode(429, "quota_exceeded", "POST", "/admin/v1/owners/b/join-tokens", "")
	join(429, b.Token, "theirs", "", "")
	admIn[any](s, 204, "DELETE", path+"/join-tokens/"+a.ID, "")
	join(401, a.Token, "mine4", "", "")
}

// Those on the owner's own nodes have a limit apart once it is set, over the
// API, in the queue and in what it shows.
func TestOwnSandboxLimit(t *testing.T) {
	s, _, _, _ := ownServer(t, store.NewMemory())
	limits := func(l string) { t.Helper(); s.setOwner("a", `{"limits":{`+l+`}}`) }
	over := func(name string, most, used int64, body string) {
		t.Helper()
		e := s.refused(429, proto.CodeQuotaExceeded, "a", "POST", "/v1/sandboxes", body)
		if e.Limit == nil || e.Limit.Name != name || e.Limit.Max != most || e.Limit.Used != used {
			t.Fatalf("%s: %+v, want %s %d of %d", body, e.Limit, name, used, most)
		}
	}
	limits(`"max_sandboxes":2`)
	own, shared := s.make("a", `{}`), s.make("a", `{"placement":"shared"}`)
	over("max_sandboxes", 2, 2, `{}`)
	over("max_sandboxes", 2, 2, `{"placement":"shared"}`)
	if o := admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", ""); o.InUse.Sandboxes != 2 || o.InUse.OwnSandboxes != nil {
		t.Fatalf("%+v", o.InUse)
	}

	limits(`"max_sandboxes":1,"max_own_sandboxes":2`)
	over("max_sandboxes", 1, 1, `{"placement":"shared"}`)
	s.make("a", `{}`)
	over("max_own_sandboxes", 2, 2, `{}`)
	for path, want := range map[string]string{"/v1/sandboxes/" + own + "/fork": "max_own_sandboxes", "/v1/sandboxes/" + shared + "/fork": "max_sandboxes"} {
		if e := s.refused(429, proto.CodeQuotaExceeded, "a", "POST", path, `{}`); e.Limit == nil || e.Limit.Name != want {
			t.Errorf("%s: %+v", path, e.Limit)
		}
	}
	if o := admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", ""); o.InUse.Sandboxes != 1 || o.InUse.OwnSandboxes == nil || *o.InUse.OwnSandboxes != 2 {
		t.Fatalf("%+v", o.InUse)
	}
	if me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", "")); *me.Owner.Limits.MaxOwnSandboxes != 2 || *me.Owner.InUse.OwnSandboxes != 2 {
		t.Fatalf("%+v", me.Owner)
	}
	s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", `{"limits":{"max_own_sandboxes":-2}}`)

	// Each side of the queue goes on by itself, whoever came first.
	w1, w2 := s.queued("a", ``), s.queued("a", `,"placement":"shared"`)
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+shared, "")
	s.becomes("a", w2.ID, proto.StateRunning)
	if got := s.nodeOfSandbox(w2.ID); got != "n1" || s.state("a", w1.ID) != "queued" {
		t.Fatalf("on %s, and the first one is %s", got, s.state("a", w1.ID))
	}
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+own, "")
	s.becomes("a", w1.ID, proto.StateRunning)
	if got := s.nodeOfSandbox(w1.ID); got != "mine" {
		t.Fatalf("on %s", got)
	}
	// Full is full: with room for others it is no reason to go there.
	limits(`"max_sandboxes":10,"max_own_sandboxes":2`)
	over("max_own_sandboxes", 2, 2, `{}`)
}

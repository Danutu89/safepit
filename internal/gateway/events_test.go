package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) events(query string) proto.EventPage {
	s.t.Helper()
	return admIn[proto.EventPage](s, 200, "GET", "/admin/v1/events?"+query, "")
}

// types are "type" or "type:reason", with a "~" before a reconciled one.
func types(p proto.EventPage) string {
	var out []string
	for _, ev := range p.Events {
		s := strings.TrimPrefix(ev.Type, "sandbox.")
		if ev.Data.Reason != "" {
			s += ":" + ev.Data.Reason
		}
		if ev.Data.Reconciled {
			s = "~" + s
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// node sends what node n1 says.
func (s *testServer) node(what string, body any) {
	s.t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/n1/"+what, strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 && rec.Code != 204 {
		s.t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
	}
}

func TestEvents(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	id := s.make("a", `{"metadata":{"job":"7"},"egress":{"allow_domains":["a.test"]}}`)
	theirs := s.make("b", `{}`)

	p := s.events("")
	if types(p) != "created:create started:create created:create started:create" || p.More || p.Cursor != p.Events[3].Cursor {
		t.Fatalf("%s %+v", types(p), p)
	}
	ev := p.Events[0]
	if ev.OwnerID != "a" || ev.Data.SandboxID != id || ev.Data.KeyID != s.keyID("a") || ev.Data.Actor != "" || ev.Data.State != "running" ||
		ev.Data.Metadata["job"] != "7" || time.Since(ev.Timestamp) > time.Minute || !strings.HasPrefix(ev.ID, "evt_") {
		t.Fatalf("%+v", ev)
	}

	// Who is behind a request on the admin address, and what is not of a sandbox.
	const asActor = proto.HeaderActor + ": user_1"
	made := admIn[proto.Sandbox](s, 201, "POST", "/v1/sandboxes", `{}`, proto.HeaderOwner+": a", asActor)
	ar := decode[proto.AccessRequest](t, s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["b.test"],"reason":"docs"}`))
	s.want(200, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["b.test"]}`) // the same one
	admIn[proto.AccessRequest](s, 200, "POST", "/v1/access-requests/"+ar.ID+"/approve", "", proto.HeaderOwner+": a", asActor)
	if rec := s.adm("DELETE", "/v1/sandboxes/"+made.ID, "", proto.HeaderOwner+": a", asActor); rec.Code != 204 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	p = s.events("after=" + p.Cursor)
	if types(p) != "created:create started:create access_request.created access_request.decided deleted:user" {
		t.Fatal(types(p))
	}
	for i, want := range []string{"user_1", "user_1", "", "user_1", "user_1"} {
		if ev := p.Events[i]; ev.Data.Actor != want || ev.OwnerID != "a" || i != 2 && i != 3 && ev.Data.KeyID != "" {
			t.Errorf("%d: %+v", i, ev)
		}
	}
	asked, decided := p.Events[2].Data, p.Events[3].Data
	if asked.Access == nil || asked.Access.ID != ar.ID || asked.Access.State != "pending" || asked.Access.Reason != "docs" || asked.SandboxID != "" ||
		decided.Access == nil || decided.Access.State != "approved" || decided.Access.DecidedAt == nil {
		t.Errorf("%+v %+v", asked.Access, decided.Access)
	}

	// Filters and pages.
	if p := s.events("owner=b&type=sandbox.started&type=sandbox.deleted"); types(p) != "started:create" || p.Events[0].Data.SandboxID != theirs {
		t.Errorf("%+v", p)
	}
	if p := s.events("limit=1"); len(p.Events) != 1 || !p.More || p.Cursor != p.Events[0].Cursor {
		t.Errorf("%+v", p)
	}
	if p := s.events("after=now"); len(p.Events) != 0 || p.More {
		t.Errorf("%+v", p)
	}
	for _, q := range []string{"after=x", "after=-1", "after=", "limit=0", "limit=x", "limit=100000", "wait_sec=61", "wait_sec=-1", "owner=", "type=sandbox.born"} {
		s.admCode(400, "invalid_request", "GET", "/admin/v1/events?"+q, "")
	}
	s.admCode(410, "cursor_expired", "GET", "/admin/v1/events?after=99999", "")
	if info := admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", ""); info.EventRetentionSec != 30*24*3600 {
		t.Errorf("%+v", info)
	}
}

// A sandbox that never ran has an event that says so, in the same way whether
// the node refused it or nobody knows.
func TestFailedCreateHasAnEvent(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }))
	defer broken.Close()
	for name, url := range map[string]string{"refused": "http://127.0.0.1:1", "nobody knows": broken.URL} {
		t.Run(name, func(t *testing.T) {
			s, _ := ownerServer(t, store.NewMemory(), false, nil)
			s.nodes.put(newNodeConn("n1", "tok", url))
			s.want(502, "a", "POST", "/v1/sandboxes", `{}`)
			if p := s.events(""); types(p) != "error:it could not be started" || p.Events[0].Data.State != "error" {
				t.Fatalf("%+v", p)
			}
		})
	}
}

func TestSnapshotEvents(t *testing.T) {
	quickRetries(t, time.Millisecond)
	s, node := ownerServer(t, store.NewMemory(), false, func(c *Config) { c.WebhooksAnywhere = true })
	s.addKey("limited", &proto.KeyPolicy{}, "")
	id, mine := s.make("a", `{}`), s.make("limited", `{}`)
	all, limited := newReceiver(t, nil), newReceiver(t, nil)
	s.addHook("a", all.URL)
	s.addHook("limited", limited.URL, proto.EventSnapshotReady, proto.EventSnapshotFailed)
	from := s.events("").Cursor

	node.saved = proto.NodeSnapshot{Runtime: "local", SizeBytes: 5 << 20}
	ready := s.save("a", id, "one")
	s.save("limited", mine, "two")
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{"max_storage_mib":12}}`)
	s.want(429, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"three"}`)

	p := s.events("after=" + from)
	if types(p) != "snapshot.created snapshot.ready snapshot.created snapshot.ready snapshot.created snapshot.failed" {
		t.Fatal(types(p))
	}
	if sn := p.Events[0].Data.Snapshot; sn == nil || sn.ID != ready.ID || sn.State != "creating" || sn.CreatedAt.IsZero() {
		t.Errorf("%+v", p.Events[0])
	}
	if sn := p.Events[1].Data.Snapshot; sn == nil || sn.ID != ready.ID || sn.State != "ready" || sn.SizeBytes != 5<<20 || p.Events[1].Data.SandboxID != "" {
		t.Errorf("%+v", p.Events[1])
	}
	if sn := p.Events[5].Data.Snapshot; sn == nil || sn.State != "error" || sn.Error == "" {
		t.Errorf("%+v", p.Events[5])
	}
	told := map[string]string{} // each in its own order
	for _, g := range all.wait(t, 6) {
		told[g.id] = g.event.Type + " " + g.event.Data.Snapshot.ID
	}
	for _, ev := range p.Events {
		if told[ev.ID] != ev.Type+" "+ev.Data.Snapshot.ID {
			t.Errorf("%+v: the webhook got %v", ev, told)
		}
	}
	// A restricted key hears of the snapshots it made.
	if got := limited.wait(t, 1); len(got) != 1 || got[0].id != p.Events[3].ID || got[0].event.Data.Snapshot.Name != "two" {
		t.Errorf("%+v", got)
	}

	// Every one that began ends: also the failed one that makes room for another
	// of its name.
	from = p.Cursor
	s.want(204, "a", "DELETE", "/v1/snapshots/one", "")
	s.want(404, "a", "DELETE", "/v1/snapshots/one", "")
	s.save("a", id, "three")
	p = s.events("after=" + from)
	if types(p) != "snapshot.deleted snapshot.deleted snapshot.created snapshot.ready" {
		t.Fatal(types(p))
	}
	if sn := p.Events[0].Data.Snapshot; sn == nil || sn.ID != ready.ID || sn.Name != "one" {
		t.Errorf("%+v", p.Events[0])
	}
	all.wait(t, 10)

	// One that its node can't make leaves nothing behind.
	s.nodes.put(newNodeConn("n1", "tok", "http://127.0.0.1:1"))
	s.want(502, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"four"}`)
	if p = s.events("after=" + p.Cursor); types(p) != "snapshot.created snapshot.failed snapshot.deleted" {
		t.Fatal(types(p))
	}
}

// Whoever waits hears of what another replica writes, and goes on after a
// restart from the same cursor.
func TestEventsWait(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, st, false, nil)
	id := s.make("a", `{}`)
	other := newTestServer(t, st, nil)
	other.keys["admin"] = s.keys["admin"]

	start := time.Now()
	if p := s.events("after=now&wait_sec=1"); len(p.Events) != 0 || time.Since(start) < time.Second {
		t.Fatalf("%+v after %v", p, time.Since(start))
	}
	answer := make(chan proto.EventPage, 1)
	go func() { answer <- other.events("after=now&wait_sec=60&type=sandbox.paused") }()
	time.Sleep(20 * time.Millisecond)
	evs := proto.NodeEvents{Events: []proto.NodeEvent{
		{ID: "evt_1", SandboxID: id, Type: proto.EventSandboxStarted, At: time.Now()}, // not asked for
		{ID: "evt_2", SandboxID: id, Type: proto.EventSandboxPaused, Reason: "idle", At: time.Now(), Actor: "user_1"},
		{ID: "evt_3", SandboxID: id, Type: proto.EventSandboxStarted, At: time.Now(), Actor: "not an actor"},
	}}
	s.node("events", evs)
	s.node("events", evs) // the answer got lost
	var p proto.EventPage
	select {
	case p = <-answer:
	case <-time.After(20 * time.Second):
		t.Fatal("it still waits")
	}
	if types(p) != "paused:idle" || p.Events[0].ID != "evt_2" || p.Events[0].Data.Actor != "user_1" {
		t.Fatalf("%+v", p)
	}
	if p := s.events("after=" + p.Events[0].Cursor); types(p) != "started" || p.Events[0].Data.Actor != "" {
		t.Fatalf("%s: %+v", types(p), p)
	}

	// A server that stops lets go of those who wait.
	go func() { answer <- other.events("after=now&wait_sec=60") }()
	time.Sleep(20 * time.Millisecond)
	other.Close()
	select {
	case <-answer:
	case <-time.After(20 * time.Second):
		t.Fatal("it still waits")
	}
}

func TestEventsExpire(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, st, false, func(c *Config) { c.EventRetention = 48 * time.Hour })
	id := s.make("a", `{}`)
	old := s.events("")
	s.pruneEventsSoon(t.Context(), time.Now().Add(47*time.Hour))
	until(t, "the first look for old events is over", func() bool { return !s.pruningEvents.Load() })
	s.events("after=" + old.Events[0].Cursor)
	s.pruneEventsSoon(t.Context(), time.Now().Add(49*time.Hour))
	until(t, "the old events are gone", func() bool {
		return s.adm("GET", "/admin/v1/events?after="+old.Events[0].Cursor, "").Code == http.StatusGone
	})
	s.admCode(410, "cursor_expired", "GET", "/admin/v1/events?after="+old.Events[0].Cursor, "")
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
	if p := s.events("after=" + old.Cursor); types(p) != "deleted:user" {
		t.Fatal(types(p))
	}
}

// What a node could not tell shows in the states it says its sandboxes have.
func TestMissedEvents(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(map[bool]string{false: "node", true: "old node"}[old], func(t *testing.T) {
			s, node := ownerServer(t, store.NewMemory(), old, nil)
			one, two := s.make("a", `{}`), s.make("a", `{}`)
			from := s.events("").Cursor
			states := map[string]string{one: proto.StateRunning, two: proto.StateRunning}
			beat := func() {
				t.Helper()
				node.mu.Lock()
				node.states, node.held = states, nil
				ids := []string{one, two}
				for id, state := range states {
					node.held = append(node.held, proto.NodeSandbox{ID: id, State: state})
				}
				node.mu.Unlock()
				hb := proto.HeartbeatRequest{SandboxIDs: &ids}
				if !old {
					hb.Features, hb.States = proto.NodeFeatures, states
				}
				s.node("heartbeat", hb)
				until(t, "the check after the heartbeat is over", func() bool {
					s.heldMu.Lock()
					defer s.heldMu.Unlock()
					return !s.heldChecks["n1"]
				})
			}
			expect := func(want string) {
				t.Helper()
				if p := s.events("after=" + from); types(p) != want {
					t.Fatalf("%q, want %q", types(p), want)
				}
			}
			beat()
			expect("")
			states = map[string]string{one: proto.StateHibernated, two: proto.StateRunning}
			beat()
			if old {
				expect("") // what it had to tell may be on its way
				beat()
			}
			expect("~stopped")
			beat()
			beat()
			expect("~stopped")
			if p := s.events("after=" + from); p.Events[0].Data.SandboxID != one || p.Events[0].Data.State != "hibernated" || p.Events[0].Data.KeyID != s.keyID("a") {
				t.Fatalf("%+v", p)
			}

			// One that is told in time is not told twice.
			states = map[string]string{one: proto.StateRunning, two: proto.StatePaused}
			if old {
				beat()
			}
			s.node("events", proto.NodeEvents{Events: []proto.NodeEvent{
				{ID: "evt_1", SandboxID: one, Type: proto.EventSandboxStarted, At: time.Now()},
				{ID: "evt_2", SandboxID: two, Type: proto.EventSandboxPaused, Reason: "idle", At: time.Now()},
			}})
			beat()
			beat()
			expect("~stopped started paused:idle")

			if !old { // it has more to tell
				states = nil
				beat()
				expect("~stopped started paused:idle")
			}
		})
	}
}

// Without an admin token nobody can follow the events, and none is kept. What is
// from before the first one comes into the stream with its state.
func TestEventsBeginWithTheFirstToken(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	row, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	row.TokenHash = store.HashKey("tok")
	if err := st.UpsertNode(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	before := s.make("a", `{}`)
	s.node("events", proto.NodeEvents{Events: []proto.NodeEvent{{ID: "evt_1", SandboxID: before, Type: proto.EventSandboxPaused, At: time.Now()}}})
	if last, err := st.LastEvent(context.Background()); err != nil || last != 0 {
		t.Fatal(last, err)
	}
	s.addAdmin()
	s.make("b", `{}`)
	p := s.events("")
	if types(p) != "created:create started:create" || p.Events[0].OwnerID != "b" {
		t.Fatalf("%+v", p)
	}
	states := map[string]string{before: proto.StatePaused, p.Events[0].Data.SandboxID: proto.StateRunning}
	s.nodes.put(newNodeConn("n1", "tok", httptestNode(t, proto.HeldSandboxes{States: states})))
	hb := proto.HeartbeatRequest{SandboxIDs: &[]string{before, p.Events[0].Data.SandboxID}, Features: proto.NodeFeatures, States: states}
	from := p.Cursor
	until(t, "a heartbeat after hooksFor", func() bool {
		s.node("heartbeat", hb)
		p = s.events("after=" + from)
		return len(p.Events) > 0
	})
	if types(p) != "~paused" || p.Events[0].Data.SandboxID != before {
		t.Fatalf("%+v", p)
	}
}

// httptestNode is the URL of a node that answers everything with v.
func httptestNode(t *testing.T, v any) string {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, v) }))
	t.Cleanup(ts.Close)
	return ts.URL
}

// The node gets who is behind a request, for its events, once it is known not
// to pass that on to the sandbox. A client can't say it for itself.
func TestActorReachesTheNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addAdmin()
	got := make(chan string, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- fmt.Sprint(r.Header.Values(proto.HeaderActor))
		w.Write([]byte(`{"state":"paused"}`))
	}))
	s.addSandbox("sb1", "a")
	for _, keeps := range []bool{true, false} {
		nc, _ := s.nodes.get("n1")
		nc.keepsActor.Store(keeps)
		want := map[bool]string{true: "[user_1]", false: "[]"}[keeps]
		for method, path := range map[string]string{"GET": "/v1/sandboxes/sb1/status", "POST": "/v1/sandboxes/sb1/pause"} {
			s.adm(method, path, "", proto.HeaderOwner+": a", proto.HeaderActor+": user_1")
			if h := <-got; h != want {
				t.Errorf("%v %s: the node got %s, want %s", keeps, path, h, want)
			}
			s.callWith("a", method, path, "", map[string]string{proto.HeaderActor: "user_2"})
			if h := <-got; h != "[]" {
				t.Errorf("%v %s: a client said who it is: %s", keeps, path, h)
			}
		}
	}
}

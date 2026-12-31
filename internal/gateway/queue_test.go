package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// queueNode is an ownerNode that knows which sandboxes it has, and can be made
// to refuse or hold up a create.
type queueNode struct {
	*ownerNode
	url string

	mu      sync.Mutex
	on      func(proto.NodeCreateRequest) int // the status it answers, 0 = it makes it
	made    []string                          // in order
	has     map[string]string                 // the owner of each
	most    map[string]int                    // how many an owner had at once
	deleted []string
}

func (n *queueNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, isOne := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/sandboxes":
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var req proto.NodeCreateRequest
		json.Unmarshal(b, &req)
		n.mu.Lock()
		on := n.on
		n.mu.Unlock()
		if on != nil {
			if code := on(req); code != 0 {
				e := proto.Error{Error: "no"}
				if code == http.StatusServiceUnavailable {
					e.Code = proto.CodeNodeFull
				}
				writeJSON(w, code, e)
				return
			}
		}
		n.mu.Lock()
		n.made = append(n.made, req.ID)
		owner := req.Env["OWNER"]
		n.has[req.ID] = owner
		n.count(owner)
		n.mu.Unlock()
	case r.Method == http.MethodDelete && isOne && !strings.Contains(id, "/"):
		n.mu.Lock()
		n.deleted = append(n.deleted, id)
		delete(n.has, id)
		n.mu.Unlock()
	}
	n.ownerNode.ServeHTTP(w, r)
}

func (n *queueNode) count(owner string) {
	c := 0
	for _, o := range n.has {
		if o == owner {
			c++
		}
	}
	n.most[owner] = max(n.most[owner], c)
}

func (n *queueNode) refuse(on func(proto.NodeCreateRequest) int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.on = on
}

func (n *queueNode) order() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.made)
}

func (n *queueNode) dropped(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Contains(n.deleted, id)
}

func queueServer(t *testing.T, st store.Store, mod func(*Config)) (*testServer, *queueNode) {
	t.Helper()
	s, inner := ownerServer(t, st, false, func(c *Config) {
		c.QueuePoll, c.WebhooksAnywhere = 10*time.Millisecond, true
		if mod != nil {
			mod(c)
		}
	})
	n := &queueNode{ownerNode: inner, has: map[string]string{}, most: map[string]int{}}
	ts := httptest.NewServer(n)
	t.Cleanup(ts.Close)
	n.url = ts.URL
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	return s, n
}

// most sets max_sandboxes.
func (s *testServer) most(owner string, n int) {
	s.t.Helper()
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/"+owner, fmt.Sprintf(`{"limits":{"max_sandboxes":%d}}`, n))
}

// queued makes a sandbox that has to wait.
func (s *testServer) queued(key, more string) proto.Sandbox {
	s.t.Helper()
	sb := decode[proto.Sandbox](s.t, s.want(201, key, "POST", "/v1/sandboxes", `{"queue_sec":60`+more+`}`))
	if sb.State != "queued" || sb.Queue == nil {
		s.t.Fatalf("%+v does not wait", sb)
	}
	return sb
}

func (s *testServer) state(key, id string) string {
	s.t.Helper()
	rec := s.call(s.t.Context(), key, "GET", "/v1/sandboxes/"+id, "")
	if rec.Code == http.StatusNotFound {
		return "gone"
	}
	return decode[proto.Sandbox](s.t, rec.Body.String()).State
}

func (s *testServer) becomes(key, id, state string) {
	s.t.Helper()
	until(s.t, id+" "+state, func() bool { return s.state(key, id) == state })
}

// of are the types of the events about id.
func (s *testServer) of(id string) string {
	s.t.Helper()
	p := s.events("limit=1000")
	p.Events = slices.DeleteFunc(p.Events, func(ev proto.AdminEvent) bool { return ev.Data.SandboxID != id })
	return types(p)
}

func TestQueue(t *testing.T) {
	s, n := queueServer(t, store.NewMemory(), nil)
	hook := newReceiver(t, nil)
	t.Cleanup(hook.Close)
	s.addHook("a", hook.URL) // no events named: all of them
	s.most("a", 1)
	running := s.make("a", `{"queue_sec":60}`) // there is a place
	s.refused(429, proto.CodeQuotaExceeded, "a", "POST", "/v1/sandboxes", `{}`)
	for _, bad := range []string{`{"queue_sec":59}`, `{"queue_sec":-1}`, `{"queue_sec":86401}`, `{"queue_sec":60,"run":{"cmd":["cat"],"stdin":"x"}}`} {
		s.refused(400, "invalid_request", "a", "POST", "/v1/sandboxes", bad)
	}
	// What is wrong with the request is said at once.
	s.want(404, "a", "POST", "/v1/sandboxes", `{"queue_sec":60,"snapshot":"none"}`)

	before := time.Now()
	one := s.queued("a", `,"name":"one","metadata":{"job":"1"},"timeout_sec":100,"env":{"PASSWORD":"hunter2"}`)
	two, three := s.queued("a", ``), s.queued("a", ``)
	if one.Name != "one" || one.Metadata["job"] != "1" || one.ExpiresAt != nil || one.Queue.Position != 1 || two.Queue.Position != 2 ||
		one.Queue.ExpiresAt.Before(before.Add(59*time.Second)) || one.Queue.ExpiresAt.After(time.Now().Add(61*time.Second)) {
		t.Errorf("%+v %+v, %+v", one, one.Queue, two.Queue)
	}
	me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", ""))
	if u := me.Owner.InUse; u.Sandboxes != 1 || u.Queued != 3 {
		t.Errorf("%+v", u)
	}
	if all, _ := s.listIDs("a", ""); !slices.Equal(all, []string{running, one.ID, two.ID, three.ID}) {
		t.Errorf("listed: %v", all)
	}
	first, next := s.listIDs("a", "?limit=2")
	rest, end := s.listIDs("a", "?limit=2&cursor="+next)
	if !slices.Equal(append(first, rest...), []string{running, one.ID, two.ID, three.ID}) || end != "" {
		t.Errorf("pages: %v %v %q", first, rest, end)
	}

	// Nothing but looking at it and deleting it, and nobody else.
	at := "/v1/sandboxes/" + one.ID
	for _, c := range [][2]string{{"POST /exec", `{"cmd":["true"]}`}, {"POST /pause", ""}, {"POST /resume", ""}, {"POST /fork", ""}, {"POST /rebuild", ""},
		{"GET /files?path=/x", ""}, {"PUT /files?path=/x", "x"}, {"GET /procs", ""}, {"PATCH ", `{"name":"x"}`}, {"POST /snapshots", `{"name":"s"}`}} {
		method, path, _ := strings.Cut(c[0], " ")
		s.refused(409, proto.CodeSandboxQueued, "a", method, at+path, c[1])
		s.want(404, "b", method, at+path, c[1])
	}
	if rec := s.preview(one.ID, 8080, "", "", false); rec.Code != 409 || !strings.Contains(rec.Body.String(), "waits for a free place") {
		t.Errorf("preview: %d %s", rec.Code, rec.Body)
	}
	s.want(404, "b", "GET", at, "")
	s.want(404, "b", "DELETE", at, "")
	if all, _ := s.listIDs("b", ""); len(all) != 0 {
		t.Errorf("b sees %v", all)
	}
	s.addKey("limited", &proto.KeyPolicy{}, "") // sees only its own
	s.want(404, "limited", "GET", at, "")
	s.want(404, "limited", "DELETE", at, "")

	// Deleted while it waits.
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+two.ID, "")
	s.want(404, "a", "GET", "/v1/sandboxes/"+two.ID, "")
	if got := decode[proto.Sandbox](t, s.want(200, "a", "GET", "/v1/sandboxes/"+three.ID, "")); got.Queue.Position != 2 {
		t.Errorf("%+v", got.Queue)
	}
	if got := s.of(two.ID); got != "queued queue_ended:user deleted:user" {
		t.Error(got)
	}

	// A place gets free.
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+running, "")
	s.becomes("a", one.ID, "running")
	got := decode[proto.Sandbox](t, s.want(200, "a", "GET", at, ""))
	if got.Queue != nil || got.Name != "one" || got.ExpiresAt == nil || got.ExpiresAt.Sub(got.CreatedAt).Round(time.Second) != 100*time.Second {
		t.Errorf("%+v", got)
	}
	n.ownerNode.policyNode.mu.Lock()
	if env := n.last.Env; env["PASSWORD"] != "hunter2" {
		t.Errorf("%v", env)
	}
	n.ownerNode.policyNode.mu.Unlock()
	if got := s.of(one.ID); got != "queued queue_ended:started created:create started:create" {
		t.Error(got)
	}
	if st := s.state("a", three.ID); st != "queued" {
		t.Errorf("three is %s", st)
	}
	var hooked []string
	for _, g := range hook.wait(t, 2+1+1+1+2+1+3) { // running, one, two, three, two ended, running deleted, one started
		if g.event.Data.SandboxID == one.ID {
			hooked = append(hooked, g.event.Type)
		}
	}
	slices.Sort(hooked)
	if !slices.Equal(hooked, []string{proto.EventSandboxCreated, proto.EventSandboxQueueEnded, proto.EventSandboxQueued, proto.EventSandboxStarted}) {
		t.Errorf("the webhook got %v", hooked)
	}
}

func TestQueueIsFull(t *testing.T) {
	s, _ := queueServer(t, store.NewMemory(), nil)
	s.most("a", 0)
	s.most("b", 0)
	for range store.MaxQueued {
		s.queued("a", "")
	}
	e := s.refused(429, proto.CodeQuotaExceeded, "a", "POST", "/v1/sandboxes", `{"queue_sec":60}`)
	if e.Limit == nil || e.Limit.Name != store.LimitQueued || e.Limit.Max != 100 || e.Limit.Used != 100 {
		t.Errorf("%+v", e.Limit)
	}
	s.queued("b", "") // has a queue of its own
}

// They start in the order they came; one that only its own key keeps waiting
// lets the others pass.
func TestQueueOrder(t *testing.T) {
	s, n := queueServer(t, store.NewMemory(), nil)
	s.addKey("ci", &proto.KeyPolicy{MaxConcurrent: 1}, "")
	s.most("a", 2)
	held, other := s.make("ci", `{}`), s.make("a", `{}`)
	blocked := s.queued("ci", "")
	var want []string
	for range 4 {
		want = append(want, s.queued("a", "").ID)
	}
	last := other
	for i, id := range want {
		s.want(204, "a", "DELETE", "/v1/sandboxes/"+last, "")
		s.becomes("a", id, "running")
		if i+1 < len(want) {
			if st := s.state("a", want[i+1]); st != "queued" {
				t.Fatalf("%d is %s", i+1, st)
			}
		}
		last = id
	}
	if got := n.order()[2:]; !slices.Equal(got, want) {
		t.Errorf("started %v, came %v", got, want)
	}
	// Although there is a place for the owner, not for the key.
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+last, "")
	time.Sleep(50 * time.Millisecond)
	if st := s.state("ci", blocked.ID); st != "queued" {
		t.Fatalf("over the limit of its key: %s", st)
	}
	s.make("a", `{"queue_sec":60}`) // and it doesn't stand in the way
	s.want(204, "ci", "DELETE", "/v1/sandboxes/"+held, "")
	s.becomes("ci", blocked.ID, "running")
}

// What holds when it starts counts, not what held when it was asked for.
func TestQueueChecksAgain(t *testing.T) {
	s, n := queueServer(t, store.NewMemory(), func(c *Config) { c.PolicyKey = testClusterSecret })
	s.addKey("revoked", nil, "")
	s.addKey("closed", nil, "")
	s.putSecret("api", "api.test", "sk-old")
	s.most("a", 0)
	revoked, large := s.queued("revoked", ""), s.queued("a", `,"vcpus":4`)
	closed, late := s.queued("closed", `,"egress":{"allow_domains":["evil.test"]}`), s.queued("a", `,"egress":{"allow_domains":["api.test"],"credentials":[{"secret":"api"}]}`)

	admIn[any](s, 204, "DELETE", "/admin/v1/owners/a/keys/keyrevoked", "")
	admIn[any](s, 200, "PATCH", "/admin/v1/owners/a/keys/keyclosed", `{"policy":{"egress":{"allow_domains":["ok.test"]}}}`)
	s.putSecret("api", "api.test", "sk-new")
	admIn[any](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{"max_sandboxes":1,"max_vcpus_per_sandbox":2}}`)
	s.becomes("a", late.ID, "running")

	for id, why := range map[string]string{revoked.ID: "revoked", large.ID: "vCPUs", closed.ID: "evil.test"} {
		until(t, id+" ended", func() bool { return strings.HasSuffix(s.of(id), "deleted:error") })
		got := s.of(id)
		if !strings.HasPrefix(got, "queued queue_ended:error error:") || !strings.Contains(got, why) {
			t.Errorf("%s: want %s", got, why)
		}
		s.want(404, "a", "GET", "/v1/sandboxes/"+id, "")
	}
	if made := n.order(); !slices.Equal(made, []string{late.ID}) {
		t.Errorf("the node made %v", made)
	}
	if p, _ := json.Marshal(n.policy(late.ID)); !strings.Contains(string(p), "sk-new") || strings.Contains(string(p), "sk-old") {
		t.Errorf("it started with another value of the secret")
	}
}

func TestQueueTimeout(t *testing.T) {
	st := store.NewMemory()
	s, _ := queueServer(t, st, nil)
	s.most("a", 0)
	late := time.Now().Add(-time.Second)
	if ok, err := st.EnqueueSandbox(t.Context(), store.QueuedSandbox{ExpiresAt: late, Sandbox: store.Sandbox{ID: "sblate", OwnerID: "a", State: store.StateQueued}}, store.Quota{}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	s.becomes("a", "sblate", "gone")
	if got := s.of("sblate"); got != "queue_ended:timeout deleted:queue_timeout" {
		t.Error(got)
	}
}

// While the owner is suspended nothing starts, and the time stands still.
func TestQueueOfASuspendedOwner(t *testing.T) {
	s, n := queueServer(t, store.NewMemory(), nil)
	s.most("a", 0)
	w := s.queued("a", "")
	s.suspend("a")
	s.applied("a")
	s.refused(403, proto.CodeOwnerSuspended, "a", "GET", "/v1/sandboxes/"+w.ID, "")
	s.most("a", 5)
	time.Sleep(50 * time.Millisecond)
	if made := n.order(); len(made) != 0 {
		t.Fatalf("started %v", made)
	}
	admIn[any](s, 200, "DELETE", "/admin/v1/owners/a/suspension", "")
	s.becomes("a", w.ID, "running")

	// The operator may take one out.
	s.most("b", 0)
	w = s.queued("b", "")
	s.suspend("b")
	admIn[any](s, 204, "DELETE", "/v1/sandboxes/"+w.ID, "", proto.HeaderOwner+": b")
	if got := s.of(w.ID); got != "queued queue_ended:user deleted:user" {
		t.Error(got)
	}
}

func fastRetry(t *testing.T) {
	old := queueRetry
	queueRetry = 10 * time.Millisecond
	t.Cleanup(func() { queueRetry = old }) // after the server closed
}

func TestQueueNodeFails(t *testing.T) {
	fastRetry(t)
	s, n := queueServer(t, store.NewMemory(), nil)
	s.most("a", 0)
	w := s.queued("a", "")
	tries := 0 // under the lock of n
	n.refuse(func(proto.NodeCreateRequest) int {
		if tries++; tries < queueTries {
			return 500
		}
		return 0
	})
	s.most("a", 1)
	s.becomes("a", w.ID, "running")
	if got := s.of(w.ID); got != "queued queue_ended:started created:create started:create" || tries != queueTries {
		t.Errorf("after %d tries: %s", tries, got)
	}

	// Not for ever.
	next := s.queued("a", "")
	n.refuse(func(proto.NodeCreateRequest) int { return 500 })
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+w.ID, "")
	s.becomes("a", next.ID, "gone")
	if got := s.of(next.ID); !strings.HasPrefix(got, "queued queue_ended:error error:") || !strings.HasSuffix(got, " deleted:error") {
		t.Error(got)
	}
	if live, err := s.cfg.Store.LiveSandboxes(t.Context(), "a"); err != nil || len(live) != 0 {
		t.Errorf("it kept its place: %v %v", live, err)
	}
	// That the nodes are full doesn't end it.
	n.refuse(nil)
	node, err := s.cfg.Store.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	node.State = "draining"
	if err := s.cfg.Store.UpsertNode(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	s.most("a", 0)
	last := s.queued("a", "")
	s.most("a", 1)
	time.Sleep(200 * time.Millisecond) // more than queueTries
	if st := s.state("a", last.ID); st != "queued" {
		t.Fatalf("without a node it is %s", st)
	}
	node.State = "ready"
	if err := s.cfg.Store.UpsertNode(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	s.becomes("a", last.ID, "running")
}

// Deleted at the moment it starts.
func TestQueueDeletedWhileItStarts(t *testing.T) {
	s, n := queueServer(t, store.NewMemory(), nil)
	s.most("a", 0)
	w := s.queued("a", "")
	at, on := make(chan struct{}), make(chan struct{})
	n.refuse(func(proto.NodeCreateRequest) int { close(at); <-on; return 0 })
	s.most("a", 1)
	<-at
	if st := s.state("a", w.ID); st != "creating" {
		t.Errorf("while it starts it is %s", st)
	}
	s.refused(409, proto.CodeSandboxQueued, "a", "POST", "/v1/sandboxes/"+w.ID+"/exec", `{"cmd":["true"]}`)
	n.refuse(nil)
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+w.ID, "")
	close(on)
	until(t, "gone from the node", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		_, has := n.has[w.ID]
		return len(n.made) == 1 && !has
	})
	s.want(404, "a", "GET", "/v1/sandboxes/"+w.ID, "")
	if got := s.of(w.ID); got != "queued queue_ended:user deleted:user" {
		t.Error(got)
	}
	s.make("a", `{}`) // its place is free
}

// The gateway that was starting one is gone, and the node has a part of it.
func TestQueueSurvivesAGateway(t *testing.T) {
	fastRetry(t)
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() store.Store {
		st, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	key := func(c *Config) { c.PolicyKey = "policy-key-of-the-tests" }
	s, _ := queueServer(t, st, key)
	s.most("a", 0)
	w, next := s.queued("a", `,"env":{"PASSWORD":"hunter2"}`), s.queued("a", "")
	s.Close()
	place := 1
	if _, err := st.SetOwner(t.Context(), "a", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: &place}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	q, err := st.ClaimQueued(t.Context(), w.ID, "dead", now, now.Add(300*time.Millisecond))
	if err != nil || q.Request == "" || strings.Contains(q.Request, "hunter2") || strings.Contains(q.Request, "PASSWORD") {
		t.Fatalf("%q %v", q.Request, err)
	}
	if err := st.PlaceQueued(t.Context(), "dead", store.Sandbox{ID: w.ID, OwnerID: "a", NodeID: "n1", TemplateID: "base", State: proto.StateCreating, CreatedAt: now, UpdatedAt: now}, store.Quota{}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st = open()
	t.Cleanup(func() { st.Close() })
	s, n := queueServer(t, st, key)
	s.becomes("a", w.ID, "running")
	if !n.dropped(w.ID) {
		t.Error("what the node may have had of it was not deleted first")
	}
	if made := n.order(); !slices.Equal(made, []string{w.ID}) {
		t.Errorf("made %v", made)
	}
	if got := s.of(w.ID); got != "queued queue_ended:started created:create started:create" {
		t.Error(got)
	}
	if st := s.state("a", next.ID); st != "queued" {
		t.Errorf("the next one is %s", st)
	}
}

// Two replicas start what waits while clients create and delete: never more
// than the limit, and everyone gets a turn.
func TestQueueOnTwoReplicas(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := func(c *Config) { c.PolicyKey = "policy-key-of-the-tests" }
	one, n := queueServer(t, st, key)
	two := newTestServer(t, st, func(c *Config) { c.QueuePoll = 10 * time.Millisecond; key(c) })
	two.nodes.put(newNodeConn("n1", "tok", n.url))
	const limit, clients, each = 3, 6, 4
	one.most("a", limit)

	var wg sync.WaitGroup
	for i := range clients {
		s := []*testServer{one, two}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range each {
				body := `{"env":{"OWNER":"a"},"queue_sec":600}`
				if (i+j)%4 == 3 {
					body = `{"env":{"OWNER":"a"}}` // doesn't wait
				}
				rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", body)
				if rec.Code == 429 && !strings.Contains(body, "queue") {
					continue
				}
				var sb proto.Sandbox
				if err := json.Unmarshal(rec.Body.Bytes(), &sb); err != nil || rec.Code != 201 {
					t.Errorf("create: %d %s", rec.Code, rec.Body)
					return
				}
				for end := time.Now().Add(20 * time.Second); s.state("a", sb.ID) != "running"; time.Sleep(3 * time.Millisecond) {
					if time.Now().After(end) {
						t.Errorf("%s never started: %s", sb.ID, s.state("a", sb.ID))
						return
					}
				}
				if rec := s.call(t.Context(), "a", "DELETE", "/v1/sandboxes/"+sb.ID, ""); rec.Code != 204 {
					t.Errorf("delete: %d %s", rec.Code, rec.Body)
				}
			}
		}()
	}
	wg.Wait()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.most["a"] > limit || n.most["a"] == 0 || len(n.has) != 0 {
		t.Errorf("at most %d at once, limit %d; left %v", n.most["a"], limit, n.has)
	}
	made := slices.Clone(n.made)
	slices.Sort(made)
	if len(slices.Compact(made)) != len(n.made) {
		t.Errorf("one was made twice: %v", n.made)
	}
}

func TestQueueOverMCP(t *testing.T) {
	s, _ := queueServer(t, store.NewMemory(), nil)
	s.most("a", 1)
	first := s.sandboxOf("a", "create_sandbox", `{"queue_sec":60}`)
	if first.State != "running" || first.Queue != nil || first.Note != "" {
		t.Errorf("%+v", first)
	}
	w := s.sandboxOf("a", "create_sandbox", `{"queue_sec":60}`)
	if w.State != "queued" || w.Queue == nil || w.Queue.Position != 1 || !strings.Contains(w.Note, "list_sandboxes") {
		t.Errorf("%+v", w)
	}
	if got := s.listed("a"); len(got) != 2 {
		t.Errorf("%v", got)
	}
	if text, failed := s.tool("a", "/mcp", "exec", `{"sandbox_id":"`+w.SandboxID+`","command":"true"}`); !failed || !strings.Contains(text, "waits for a free place") {
		t.Errorf("exec: %s", text)
	}
	if text, failed := s.tool("a", "/mcp", "stop_sandbox", `{"sandbox_id":"`+w.SandboxID+`"}`); failed {
		t.Errorf("stop: %s", text)
	}
	if got := s.listed("a"); !slices.Equal(got, []string{first.SandboxID}) {
		t.Errorf("%v", got)
	}
}

// listQueued lets a test do something between two looks of one request.
type listQueued struct {
	store.Store
	before func(look int)
	looks  int
}

type lookedAt struct{}

func (l *listQueued) ListQueued(ctx context.Context, owner string) ([]store.QueuedSandbox, error) {
	if ctx.Value(lookedAt{}) != nil {
		l.looks++
		l.before(l.looks)
	}
	return l.Store.ListQueued(ctx, owner)
}

// GET always has an answer, also when the sandbox gets its place while it looks.
func TestQueueGetWhileItStarts(t *testing.T) {
	st := &listQueued{Store: store.NewMemory()}
	s, n := queueServer(t, st, nil)
	s.most("a", 0)
	w := s.queued("a", "")
	at, on := make(chan struct{}), make(chan struct{})
	defer close(on)
	n.refuse(func(proto.NodeCreateRequest) int { close(at); <-on; return 0 })
	st.before = func(look int) {
		if look == 2 {
			s.most("a", 1)
			<-at // its node is making it
		}
	}
	rec := s.call(context.WithValue(t.Context(), lookedAt{}, true), "a", "GET", "/v1/sandboxes/"+w.ID, "")
	if rec.Code != 200 || decode[proto.Sandbox](t, rec.Body.String()).State != "creating" || st.looks < 2 {
		t.Errorf("after %d looks: %d %s", st.looks, rec.Code, rec.Body)
	}
}

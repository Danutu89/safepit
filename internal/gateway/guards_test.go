package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// guardNode is a queueNode whose guest calls can be held up, and which does what
// it is told with /guard unless it is old.
type guardNode struct {
	*queueNode
	url string

	mu     sync.Mutex
	guards map[string]proto.NodeGuard
	told   int
	open   int           // guest calls at this moment
	hold   chan struct{} // they end when it is closed; nil: at once
	late   func()        // called once, before the next guard holds
	cut    bool          // the answer to that one is lost
}

func (n *guardNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, _ := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/")
	id, op, _ := strings.Cut(path, "/")
	switch {
	case op == "guard" && !n.old:
		var g proto.NodeGuard
		if err := json.NewDecoder(r.Body).Decode(&g); err != nil {
			writeJSON(w, http.StatusBadRequest, proto.Error{Error: err.Error()})
			return
		}
		n.mu.Lock()
		late := n.late
		n.late = nil
		n.mu.Unlock()
		if late != nil {
			late()
		}
		n.mu.Lock()
		n.guards[id] = g
		n.told++
		cut := late != nil && n.cut
		n.mu.Unlock()
		if cut {
			panic(http.ErrAbortHandler)
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id})
		return
	case op == "guard":
		http.NotFound(w, r)
		return
	case strings.HasPrefix(op, "guest/"):
		n.mu.Lock()
		n.open++
		hold := n.hold
		n.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
		n.mu.Lock()
		n.open--
		n.mu.Unlock()
		writeJSON(w, http.StatusOK, proto.ExecResult{Stdout: "ok"})
		return
	}
	n.queueNode.ServeHTTP(w, r)
}

func (n *guardNode) guard(id string) proto.NodeGuard {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.guards[id]
}

func (n *guardNode) holds(hold chan struct{}) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hold = hold
}

func (n *guardNode) opened() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.open
}

func guardServer(t *testing.T, st store.Store, mod func(*Config)) (*testServer, *guardNode) {
	t.Helper()
	s, inner := queueServer(t, st, mod)
	n := &guardNode{queueNode: inner, guards: map[string]proto.NodeGuard{}}
	ts := httptest.NewServer(n)
	t.Cleanup(ts.Close)
	n.url = ts.URL
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	return s, n
}

func (s *testServer) setOwner(owner, body string) proto.Owner {
	s.t.Helper()
	return admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/"+owner, body)
}

const cardRequired = `{"starts_blocked":{"code":"card_required","message":"Add a card.","url":"https://app.example.com/billing"}}`

func TestGuardsAreChecked(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	for _, body := range []string{
		`{"limits":{"max_snapshots":-2}}`, `{"limits":{"max_requests":0}}`, `{"limits":{"max_starts":{"minute":-2}}}`, `{"limits":{"max_starts":{"week":2}}}`,
		`{"starts_blocked":{"code":"card_required"}}`, `{"starts_blocked":{"message":"m"}}`,
		`{"starts_blocked":{"code":"Card","message":"m"}}`, `{"starts_blocked":{"code":"1card","message":"m"}}`,
		`{"starts_blocked":{"code":"forbidden","message":"m"}}`, `{"starts_blocked":{"code":"quota_exceeded","message":"m"}}`, `{"starts_blocked":{"code":"method_not_allowed","message":"m"}}`,
		`{"starts_blocked":{"code":"c","message":"a\nb"}}`, `{"starts_blocked":{"code":"c","message":"` + strings.Repeat("x", 501) + `"}}`,
		`{"starts_blocked":{"code":"c","message":"m","url":"http://x.org"}}`, `{"starts_blocked":{"code":"c","message":"m","url":"https:x"}}`,
		`{"starts_blocked":{"code":"c","message":"m","url":"javascript:alert(1)"}}`, `{"starts_blocked":{"code":"c","message":"m","url":"https://u:p@x.org"}}`,
	} {
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", body)
	}
	o := s.setOwner("a", `{"limits":{"max_snapshots":5,"max_requests":32,"max_starts":{"minute":3,"day":100}}}`)
	if *o.Limits.MaxSnapshots != 5 || *o.Limits.MaxRequests != 32 || *o.Limits.MaxStarts.Minute != 3 || o.Limits.MaxStarts.Hour != nil || o.InUse.Starts == nil {
		t.Fatalf("%+v", o)
	}
	s.make("a", `{}`)
	if o = s.setOwner("a", cardRequired); o.StartsBlocked == nil || o.Limits.MaxSnapshots == nil || o.InUse.Starts.Minute != 1 {
		t.Fatalf("%+v", o)
	}
	me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", ""))
	if me.Owner == nil || me.Owner.StartsBlocked == nil || *me.Owner.StartsBlocked != *o.StartsBlocked || *me.Owner.Limits.MaxStarts.Day != 100 || me.Owner.InUse.Starts.Day != 1 {
		t.Fatalf("%+v", me.Owner)
	}
	if o = s.setOwner("a", `{"limits":{}}`); o.StartsBlocked == nil || o.Limits != (proto.OwnerLimits{}) || o.InUse.Starts != nil {
		t.Fatalf("limits are apart from starts_blocked: %+v", o)
	}
	if o = s.setOwner("a", `{"starts_blocked":{}}`); o.StartsBlocked != nil {
		t.Fatalf("%+v", o.StartsBlocked)
	}
}

// Nothing starts, whichever way it comes, and all that needs no start works.
func TestStartsBlocked(t *testing.T) {
	for name, old := range map[string]bool{"a node that knows": false, "an older node": true} {
		t.Run(name, func(t *testing.T) {
			s, n := guardServer(t, store.NewMemory(), nil)
			runs, sleeps := s.make("a", `{}`), s.make("a", `{}`)
			other := s.make("b", `{}`)
			if old {
				n.old = true
				row, err := s.cfg.Store.GetNode(t.Context(), "n1")
				if err != nil {
					t.Fatal(err)
				}
				row.Features = "suspend,usage"
				if err := s.cfg.Store.UpsertNode(t.Context(), row); err != nil {
					t.Fatal(err)
				}
			}
			s.want(200, "a", "POST", "/v1/sandboxes/"+sleeps+"/pause", "")
			s.setOwner("a", cardRequired)

			blocked := func(method, path, body string) {
				t.Helper()
				e := s.refused(403, "card_required", "a", method, path, body)
				if e.Error != "Add a card." || e.URL != "https://app.example.com/billing" || e.Retryable {
					t.Errorf("%s %s: %+v", method, path, e)
				}
			}
			one := "/v1/sandboxes/" + sleeps
			blocked("POST", "/v1/sandboxes", `{}`)
			blocked("POST", "/v1/sandboxes", `{"queue_sec":60}`)
			blocked("POST", "/v1/sandboxes/"+runs+"/fork", ``)
			blocked("POST", "/v1/sandboxes/"+runs+"/fork", `{"count":2}`)
			blocked("POST", "/v1/snapshots/import", `{"name":"x","image":"alpine"}`)
			blocked("POST", one+"/exec", `{"shell":"true"}`)
			blocked("GET", one+"/files?path=/x", ``)
			blocked("POST", one+"/resume", ``)
			blocked("POST", one+"/wake", ``)
			blocked("POST", one+"/rebuild", ``)
			blocked("PATCH", one, `{"disk_mib":8192}`)
			blocked("PUT", one+"/leases/x", `{"ttl_sec":60}`)
			blocked("POST", one+"/desktop/start", ``)
			mcp := s.want(200, "a", "POST", "/mcp/"+sleeps, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"command":"true"}}}`)
			if !strings.Contains(mcp, "Add a card. (https://app.example.com/billing)") || !strings.Contains(mcp, `"isError":true`) {
				t.Errorf("a tool says %s", mcp)
			}
			if old { // the other one refuses by itself
				req := httptest.NewRequest("GET", "http://80-"+sleeps+".safepit.test.local/", nil)
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != 403 || strings.Contains(rec.Body.String(), "card") {
					t.Errorf("a preview: %d %s", rec.Code, rec.Body)
				}
			}

			s.want(200, "a", "POST", "/v1/sandboxes/"+runs+"/exec", `{"shell":"true"}`)
			s.want(200, "a", "GET", one, "")
			s.want(200, "a", "GET", "/v1/sandboxes", "")
			s.want(200, "a", "PATCH", one, `{"name":"n"}`)
			s.want(200, "b", "POST", "/v1/sandboxes/"+other+"/exec", `{"shell":"true"}`)
			s.make("b", `{}`)

			until(t, "the node told, if it can be", func() bool { return old || n.guard(runs).NoStart != nil && n.guard(sleeps).NoStart != nil })
			if n.guard(other).NoStart != nil {
				t.Error("somebody else's sandbox may not start either")
			}
			s.setOwner("a", `{"starts_blocked":{}}`)
			s.want(200, "a", "POST", one+"/resume", "")
			s.make("a", `{}`)
			until(t, "the node told that it is over", func() bool { return n.guard(runs).NoStart == nil && n.guard(sleeps).NoStart == nil })
			s.want(204, "a", "DELETE", one, "")
		})
	}
}

// The next request finds a node that knows, also when no loop was there to tell
// it, and it is told once.
func TestGuardBeforeARequest(t *testing.T) {
	s, n := guardServer(t, store.NewMemory(), func(c *Config) { c.OwnerCheck = time.Hour })
	id := s.make("a", `{}`)
	why := proto.StartsBlocked{Code: "c", Message: "m"}
	if _, err := s.cfg.Store.SetOwner(t.Context(), "a", store.OwnerChange{StartsBlocked: &why}); err != nil { // as another replica does
		t.Fatal(err)
	}
	for range 3 {
		s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
	}
	if g := n.guard(id); g.NoStart == nil || *g.NoStart != why || n.told != 1 {
		t.Errorf("told %d times, and has %+v", n.told, g)
	}
}

// Two requests tell the node at once, and what the older one says gets there last:
// the next request tells it again.
func TestGuardThatArrivesLate(t *testing.T) {
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprintf("cut=%v", cut), func(t *testing.T) {
			s, n := guardServer(t, store.NewMemory(), func(c *Config) { c.OwnerCheck = time.Hour })
			id := s.make("a", `{}`)
			set := func(b proto.StartsBlocked) {
				t.Helper()
				if _, err := s.cfg.Store.SetOwner(t.Context(), "a", store.OwnerChange{StartsBlocked: &b}); err != nil {
					t.Fatal(err)
				}
			}
			there, goOn, older := make(chan struct{}), make(chan struct{}), make(chan int, 1)
			n.mu.Lock()
			n.late, n.cut = func() { close(there); <-goOn }, cut
			n.mu.Unlock()

			set(proto.StartsBlocked{Code: "c", Message: "m"})
			go func() { older <- s.call(context.Background(), "a", "GET", "/v1/sandboxes/"+id, "").Code }()
			select {
			case <-there:
			case <-time.After(10 * time.Second):
				t.Fatal("the node was not told")
			}
			set(proto.StartsBlocked{})
			s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
			close(goOn)
			if code := <-older; code != 200 {
				t.Fatalf("the older request: %d", code)
			}
			if g := n.guard(id); g.NoStart == nil {
				t.Fatalf("the older one didn't arrive last: %+v", g)
			}

			s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
			if g := n.guard(id); g.NoStart != nil {
				t.Errorf("the node still has what held before: %+v", g.NoStart)
			}
			told := n.told
			s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
			if n.told != told {
				t.Error("and is told again although it knows")
			}
		})
	}
}

// ---- max_requests ----

// execs sends n at once, held open by the node, through the servers in turn, and
// returns the statuses once held of them are open and the others answered.
func execs(t *testing.T, n *guardNode, id string, total, held int, through ...*testServer) (codes []int) {
	t.Helper()
	hold := make(chan struct{})
	n.holds(hold)
	defer n.holds(nil)
	out := make(chan int, total)
	for i := range total {
		s := through[i%len(through)]
		go func() {
			rec := s.call(context.Background(), "a", "POST", "/v1/sandboxes/"+id+"/exec", `{"shell":"sleep 1"}`)
			if rec.Code == 429 {
				var e apiErrorBody
				if json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Code != "quota_exceeded" || !e.Retryable || e.RetryAfterSec != 1 || e.Limit == nil || e.Limit.Name != "max_requests" || e.Limit.Max != int64(held) {
					t.Errorf("one too many: %s", rec.Body)
				}
			}
			out <- rec.Code
		}()
	}
	for range total - held {
		select {
		case code := <-out:
			codes = append(codes, code)
		case <-time.After(20 * time.Second):
			t.Fatalf("%d are open and only %v refused", n.opened(), codes)
		}
	}
	// The one refused waited requestsWait, and some of those let through may still be
	// on their way to the node on a slow machine: none of them ends while held.
	for deadline := time.Now().Add(10 * time.Second); n.opened() < held && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if open := n.opened(); open != held {
		t.Errorf("%d reached the node, the limit is %d", open, held)
	}
	close(hold)
	for range held {
		codes = append(codes, <-out)
	}
	slices.Sort(codes)
	return codes
}

func TestRequestsAtOnce(t *testing.T) {
	shared := func(t *testing.T) store.Store {
		st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	for name, start := range map[string]func(t *testing.T) (*guardNode, []*testServer){
		"one gateway": func(t *testing.T) (*guardNode, []*testServer) {
			s, n := guardServer(t, store.NewMemory(), nil)
			return n, []*testServer{s}
		},
		"two replicas": func(t *testing.T) (*guardNode, []*testServer) {
			st := shared(t)
			mod := func(id string) func(*Config) {
				return func(c *Config) {
					c.HA, c.ReplicaID, c.ClusterSecret, c.PolicyKey = true, id, "cluster-secret-of-the-tests", "policy-key-of-the-tests"
				}
			}
			one, n := guardServer(t, st, mod("r1"))
			two := newTestServer(t, st, mod("r2"))
			two.nodes.put(newNodeConn("n1", "tok", n.url))
			return n, []*testServer{one, two}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n, through := start(t)
			s := through[0]
			id := s.make("a", `{}`)
			s.setOwner("a", `{"limits":{"max_requests":32}}`)
			want := append(slices.Repeat([]int{200}, 32), 429)
			for round := range 2 { // what ended makes room again
				if got := execs(t, n, id, 33, 32, through...); !slices.Equal(got, want) {
					t.Fatalf("round %d: %v", round, got)
				}
			}
			// Those that follow each other are never too many.
			s.setOwner("a", `{"limits":{"max_requests":1}}`)
			for i := range 20 {
				if rec := through[i%len(through)].call(t.Context(), "a", "POST", "/v1/sandboxes/"+id+"/exec", `{"shell":"x"}`); rec.Code != 200 {
					t.Fatalf("call %d: %d %s", i, rec.Code, rec.Body)
				}
			}
			// What doesn't reach the sandbox isn't counted.
			hold := make(chan struct{})
			n.holds(hold)
			done := make(chan int, 1)
			go func() {
				done <- s.call(context.Background(), "a", "POST", "/v1/sandboxes/"+id+"/exec", `{"shell":"x"}`).Code
			}()
			until(t, "the one is open", func() bool { return n.opened() == 1 })
			s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
			s.want(200, "a", "GET", "/v1/sandboxes", "")
			s.make("a", `{}`)
			tool := func(name, args string) string {
				return s.want(200, "a", "POST", "/mcp/"+id, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
			}
			if got := tool("get_preview_url", `{"port":80}`); strings.Contains(got, `"isError":true`) {
				t.Error(got)
			}
			if got := tool("exec", `{"command":"x"}`); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "try again") || strings.Contains(got, "stop_sandbox") {
				t.Error(got)
			}
			close(hold)
			if code := <-done; code != 200 {
				t.Error(code)
			}
			for _, s := range through {
				until(t, "nothing is counted any more", func() bool {
					s.openReqs.mu.Lock()
					defer s.openReqs.mu.Unlock()
					return len(s.openReqs.of) == 0
				})
			}
		})
	}
}

// A store that fails refuses, and what it may have counted is taken back.
func TestRequestsWithoutTheStore(t *testing.T) {
	var mu sync.Mutex
	var fail error
	said := map[string]int{}
	o := &openRequests{base: context.Background, warn: func(string, ...any) {}, tell: func(_ context.Context, owner string, n, most int) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		said[owner] = n
		return true, fail
	}}
	set := func(err error) { mu.Lock(); defer mu.Unlock(); fail = err }
	set(errors.New("gone"))
	if _, err := o.hold(t.Context(), "a", 2); err == nil {
		t.Fatal("counted without the store")
	}
	set(nil)
	until(t, "taken back", func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		return len(o.of) == 0 && said["a"] == 0
	})
	done, err := o.hold(t.Context(), "a", 2)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	clear(said) // the replica was thrown out of the store
	mu.Unlock()
	o.again()
	mu.Lock()
	if said["a"] != 1 {
		t.Errorf("said %v", said)
	}
	mu.Unlock()
	done()
	done() // once is enough
	until(t, "over", func() bool { mu.Lock(); defer mu.Unlock(); return said["a"] == 0 })
}

// Whatever comes and goes, the store never has fewer than are open.
func TestRequestsNeverTooFew(t *testing.T) {
	var mu sync.Mutex
	said, open, most := 0, 0, 0
	o := &openRequests{base: context.Background, warn: func(string, ...any) {}, tell: func(_ context.Context, _ string, n, limit int) (bool, error) {
		time.Sleep(time.Duration(n%3) * 100 * time.Microsecond)
		mu.Lock()
		defer mu.Unlock()
		if limit >= 0 && n > limit {
			return false, nil
		}
		said = n
		return true, nil
	}}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 25 {
				done, err := o.hold(t.Context(), "a", 8)
				if err != nil {
					continue // it was one too many for too long
				}
				mu.Lock()
				open++
				most = max(most, open)
				if said < open {
					t.Errorf("%d are open and the store has %d", open, said)
				}
				mu.Unlock()
				time.Sleep(time.Duration((i+j)%5) * time.Millisecond)
				mu.Lock()
				open--
				mu.Unlock()
				done()
			}
		}()
	}
	wg.Wait()
	if most == 0 || most > 8 {
		t.Errorf("%d at once", most)
	}
}

// ---- max_starts ----

func TestStartsOfAnOwner(t *testing.T) {
	s, n := guardServer(t, store.NewMemory(), nil)
	s.setOwner("a", `{"limits":{"max_starts":{"minute":3,"hour":50}}}`)
	id := s.make("a", `{}`)
	e := s.refused(429, "quota_exceeded", "a", "POST", "/v1/sandboxes/"+id+"/fork", `{"count":4}`)
	if e.Retryable || e.RetryAfterSec != 0 || e.Limit == nil || *e.Limit != (proto.ErrorLimit{Name: "max_starts_minute", Max: 3, Asked: 4, Used: 1}) {
		t.Errorf("more at once than there may ever be: %+v %+v", e, e.Limit)
	}
	s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/fork", ``)
	// What fails to start is taken back.
	n.refuse(func(proto.NodeCreateRequest) int { return 500 })
	for range 5 {
		s.want(500, "a", "POST", "/v1/sandboxes", `{}`)
	}
	n.refuse(nil)
	// The same request counts once.
	for range 3 {
		if rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, map[string]string{proto.HeaderIdempotencyKey: "k"}); rec.Code != 201 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	e = s.refused(429, "quota_exceeded", "a", "POST", "/v1/sandboxes", `{}`)
	if !e.Retryable || e.RetryAfterSec < 50 || e.RetryAfterSec > 60 || *e.Limit != (proto.ErrorLimit{Name: "max_starts_minute", Max: 3, Asked: 1, Used: 3}) {
		t.Errorf("one more: %+v %+v", e, e.Limit)
	}
	s.want(200, "a", "POST", "/v1/sandboxes/"+id+"/pause", "")
	s.want(200, "a", "POST", "/v1/sandboxes/"+id+"/resume", "")
	s.want(202, "a", "POST", "/v1/sandboxes/"+id+"/rebuild", "")

	// One may wait for it, and starts when there is one left.
	w := s.queued("a", "")
	time.Sleep(50 * time.Millisecond)
	if got := s.state("a", w.ID); got != "queued" {
		t.Fatalf("it is %s", got)
	}
	s.setOwner("a", `{"limits":{"max_starts":{"minute":4}}}`)
	s.becomes("a", w.ID, "running")
	// And one whose owner may start nothing by its turn ends.
	w = s.queued("a", "")
	s.setOwner("a", cardRequired)
	time.Sleep(30 * time.Millisecond)
	if got := s.state("a", w.ID); got != "queued" {
		t.Fatalf("its turn has not come, and it is %s", got)
	}
	s.setOwner("a", `{"limits":{}}`)
	s.becomes("a", w.ID, "gone")
	if got := s.of(w.ID); !strings.Contains(got, "error:Add a card.") {
		t.Errorf("events %s", got)
	}
}

func TestSnapshotsOfAnOwner(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	id := s.make("a", `{}`)
	s.setOwner("a", `{"limits":{"max_snapshots":1}}`)
	save := func(name string) (string, string) {
		return "/v1/sandboxes/" + id + "/snapshots", fmt.Sprintf(`{"name":%q}`, name)
	}
	path, body := save("one")
	s.want(201, "a", "POST", path, body)
	path, body = save("two")
	e := s.refused(429, "quota_exceeded", "a", "POST", path, body)
	if *e.Limit != (proto.ErrorLimit{Name: "max_snapshots", Max: 1, Used: 1}) || e.RetryAfterSec != 60 {
		t.Errorf("%+v %+v", e, e.Limit)
	}
	if u := admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", "").InUse; u.Snapshots != 1 {
		t.Errorf("%+v", u)
	}
	s.setOwner("a", `{"limits":{"max_snapshots":-1}}`)
	s.want(201, "a", "POST", path, body)
}

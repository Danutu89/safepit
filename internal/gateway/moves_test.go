package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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

// moveNode is a node of the protocol in proto/move.go, whose sandboxes are only
// names. The store that nodes share is not there: the bundle has all.
type moveNode struct {
	id string
	mu sync.Mutex
	// has is the state of each sandbox that is this node's, out what it gave out
	// and in what arrived, by sandbox, until a settle.
	has, out, in map[string]string
	moves        map[string]string
	open         map[string]int
	calls        []string
	refuse       map[string]*proto.Error // by step: a 409
	cut          string                  // this step is done, and its answer is lost
	lostBefore   string                  // this step never arrives
	block        chan struct{}           // out waits for it
	served       []string                // bodies that a sandbox got
	bucket       map[string]string       // the records that a take finds, by sandbox
	noRoom       bool                    // none that sleeps here wakes
	wakes        int                     // reserves of room for one that is to wake
}

func newMoveNode(id string) *moveNode {
	return &moveNode{id: id, has: map[string]string{}, out: map[string]string{}, in: map[string]string{}, moves: map[string]string{},
		refuse: map[string]*proto.Error{}}
}

func (n *moveNode) where(id string) (own, gone, arriving string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.has[id], n.out[id], n.in[id]
}

func (n *moveNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := sandboxOfPath(r.URL.Path)
	_, step, moving := strings.Cut(r.URL.Path, "/move/")
	n.mu.Lock()
	if r.URL.Path == "/internal/v1/held" {
		defer n.mu.Unlock()
		holds(slices.Collect(maps.Keys(n.has))...)(w)
		return
	}
	if !moving {
		defer n.mu.Unlock()
		if n.out[id] != "" || n.in[id] != "" {
			w.Header().Set(proto.HeaderMoving, "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if n.has[id] == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if n.noRoom && n.has[id] == proto.StateHibernated && r.Method != http.MethodDelete && !strings.HasSuffix(r.URL.Path, "/guard") {
			w.Header().Set(proto.HeaderNodeFull, "1")
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusServiceUnavailable, proto.Error{Error: "no room", Code: proto.CodeNodeFull})
			return
		}
		b, _ := io.ReadAll(r.Body)
		n.served = append(n.served, string(b))
		if r.Method == http.MethodDelete {
			delete(n.has, id)
		}
		fmt.Fprintf(w, `{"id":%q,"state":%q}`, id, n.has[id])
		return
	}
	n.calls = append(n.calls, step)
	block, lost := n.block, n.lostBefore == step
	if e := n.refuse[step]; e != nil {
		n.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(e)
		return
	}
	n.mu.Unlock()
	if lost {
		panic(http.ErrAbortHandler)
	}
	if step == "out" && block != nil {
		<-block
	}
	var req struct {
		MoveID string `json:"move_id"`
		Yours  bool   `json:"yours"`
		State  string `json:"state"`
		Sleep  string `json:"sleep"`
		Later  bool   `json:"unreported"`
		Wake   bool   `json:"wake"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	n.mu.Lock()
	defer n.mu.Unlock()
	var ans any = struct{}{}
	switch step {
	case "ask":
		if n.has[id] == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ans = proto.MoveOffer{State: n.has[id], Open: n.open, Needs: json.RawMessage(`{"a":1}`)}
	case "reserve":
		n.moves[id] = req.MoveID
		if req.Wake {
			n.wakes++
		}
	case "out":
		if n.has[id] != "" {
			n.out[id], n.moves[id] = n.has[id], req.MoveID
			delete(n.has, id)
		}
		ans = proto.MoveBundle{State: n.out[id], Sealed: []byte("sealed")}
	case "in":
		n.in[id], n.moves[id] = req.State, req.MoveID
	case "take":
		code := ""
		switch rec := n.bucket[id]; {
		case rec == "":
			code = proto.CodeSleepMissing
		case rec != req.Sleep && !req.Later:
			code = proto.CodeSleepUnreported
		}
		if code != "" {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(proto.Error{Code: code, Error: code})
			return
		}
		n.in[id], n.moves[id] = proto.StateHibernated, req.MoveID
		ans = proto.MoveTaken{}
	case "forget":
		delete(n.has, id)
	case "settle":
		got := proto.MoveSettled{State: n.has[id]}
		if n.moves[id] == req.MoveID {
			if req.Yours {
				got.State = n.in[id] + n.out[id]
				n.has[id] = got.State
			}
			delete(n.moves, id)
			delete(n.in, id)
			delete(n.out, id)
		}
		ans = got
	}
	if n.cut == step {
		panic(http.ErrAbortHandler)
	}
	json.NewEncoder(w).Encode(ans)
}

// heartbeat is what the node says of its moves, as its loop would.
func (n *moveNode) heartbeat() map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := map[string]string{}
	for id, move := range n.moves {
		m[id] = move
	}
	return m
}

type moveWorld struct {
	*testServer
	st    store.Store
	nodes map[string]*moveNode
}

func newMoveWorld(t *testing.T) *moveWorld {
	t.Helper()
	fast := func(d *time.Duration, to time.Duration) {
		old := *d
		*d = to
		t.Cleanup(func() { *d = old })
	}
	fast(&moveEvery, 5*time.Millisecond)
	fast(&moveRetry, 10*time.Millisecond)
	fast(&movePoll, 5*time.Millisecond)
	fast(&moveAskAgain, time.Millisecond)
	st := store.NewMemory()
	log := &strings.Builder{}
	var mu sync.Mutex
	s := newTestServer(t, st, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(writerFunc(func(b []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return log.Write(b)
		}), nil))
	})
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if t.Failed() {
			t.Logf("log:\n%s", log)
		}
	})
	w := &moveWorld{testServer: s, st: st, nodes: map[string]*moveNode{}}
	for _, id := range []string{"a", "b"} {
		w.node(id, 10)
	}
	return w
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func (w *moveWorld) node(id string, capacity int, owner ...string) *moveNode {
	w.t.Helper()
	n := newMoveNode(id)
	srv := httptest.NewUnstartedServer(n)
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	srv.Start()
	w.t.Cleanup(srv.Close)
	now := time.Now().UTC()
	if err := w.st.UpsertNode(w.t.Context(), store.Node{ID: id, OwnerID: strings.Join(owner, ""), URL: srv.URL, Runtime: "local", State: "ready", Capacity: capacity, LastHeartbeat: now, CreatedAt: now,
		Features: storedFeatures(proto.NodeFeatures)}); err != nil {
		w.t.Fatal(err)
	}
	w.Server.nodes.put(w.newNodeConn(id, "tok", srv.URL))
	w.nodes[id] = n
	return n
}

func (w *moveWorld) sandbox(id, node, state string) {
	w.t.Helper()
	if err := w.st.CreateSandbox(w.t.Context(), store.Sandbox{ID: id, OwnerID: "a", TemplateID: "base", NodeID: node, Runtime: "local", State: state,
		APIKeyID: w.keyID("a"), CreatedAt: time.Now().UTC()}); err != nil {
		w.t.Fatal(err)
	}
	n := w.nodes[node]
	n.mu.Lock()
	defer n.mu.Unlock()
	n.has[id] = state
}

func (w *moveWorld) ask(r store.MoveRequest) {
	w.t.Helper()
	now := time.Now().UTC()
	if r.Until.IsZero() {
		r.Until = now.Add(time.Minute)
	}
	r.State, r.CreatedAt, r.UpdatedAt = store.MoveWaiting, now, now
	if err := w.st.RequestMoves(w.t.Context(), []store.MoveRequest{r}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *moveWorld) request(id string) store.MoveRequest {
	w.t.Helper()
	rs, err := w.st.ListMoves(w.t.Context(), "", id)
	if err != nil || len(rs) != 1 {
		w.t.Fatalf("%v, %v", rs, err)
	}
	return rs[0]
}

func (w *moveWorld) until(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("not so after 10 s: %s", what)
		}
	}
}

// one checks that exactly the node of the row has the sandbox, as its own.
func (w *moveWorld) one(id, state string) string {
	w.t.Helper()
	w.until("one node has "+id, func() bool {
		sb, err := w.st.GetSandbox(w.t.Context(), id)
		if err != nil || sb.MoveID != "" || sb.State != state {
			return false
		}
		for name, n := range w.nodes {
			own, gone, arriving := n.where(id)
			if gone != "" || arriving != "" || (own != "") != (name == sb.NodeID) {
				return false
			}
		}
		return true
	})
	sb, _ := w.st.GetSandbox(w.t.Context(), id)
	return sb.NodeID
}

func TestSandboxMoves(t *testing.T) {
	w := newMoveWorld(t)
	for _, state := range []string{proto.StateRunning, proto.StatePaused, proto.StateHibernated} {
		id := "sb-" + state
		w.sandbox(id, "a", state)
		w.ask(store.MoveRequest{SandboxID: id, From: "a"})
		w.until("it moved", func() bool { return w.request(id).State == store.MoveDone })
		if at := w.one(id, state); at != "b" || w.request(id).To != "b" {
			t.Errorf("%s is on %s, the answer says %s", id, at, w.request(id).To)
		}
	}
	if calls := w.nodes["a"].calls[:3]; !slices.Equal(calls, []string{"ask", "out", "settle"}) {
		t.Errorf("calls to a: %v", calls)
	}
	if calls := w.nodes["b"].calls[:3]; !slices.Equal(calls, []string{"reserve", "in", "settle"}) {
		t.Errorf("calls to b: %v", calls)
	}

	// Only to look changes nothing.
	w.sandbox("look", "a", proto.StateRunning)
	w.ask(store.MoveRequest{SandboxID: "look", From: "a", Check: true})
	w.until("it was checked", func() bool { return w.request("look").State == store.MoveChecked })
	if at := w.one("look", proto.StateRunning); at != "a" || slices.Contains(w.nodes["a"].calls[9:], "out") {
		t.Errorf("a check moved it to %s: %v", at, w.nodes["a"].calls)
	}
}

func TestMoveThatCannotBe(t *testing.T) {
	w := newMoveWorld(t)
	a, b := w.nodes["a"], w.nodes["b"]
	fails := func(id, note string, r store.MoveRequest) {
		t.Helper()
		w.sandbox(id, "a", proto.StateRunning)
		r.SandboxID, r.From = id, "a"
		w.ask(r)
		w.until("it failed", func() bool { return w.request(id).State == store.MoveFailed })
		if got := w.request(id).Note; !strings.Contains(got, note) {
			t.Errorf("%s: %q, want %q", id, got, note)
		}
		if at := w.one(id, proto.StateRunning); at != "a" {
			t.Errorf("%s is on %s", id, at)
		}
	}
	set := func(n *moveNode, step string, e *proto.Error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.refuse[step] = e
	}
	fails("s1", "no other node nope", store.MoveRequest{To: "nope"})
	set(a, "ask", &proto.Error{Code: proto.CodeMoveUnable, Error: "no snapshots here"})
	fails("s2", "no snapshots here", store.MoveRequest{})
	set(a, "ask", nil)
	set(b, "reserve", &proto.Error{Code: proto.CodeMoveUnable, Error: "another store"})
	fails("s3", "b: node: another store", store.MoveRequest{})
	set(b, "reserve", &proto.Error{Code: proto.CodeMoveFull, Error: "full"})
	fails("s4", "full", store.MoveRequest{Until: time.Now().Add(50 * time.Millisecond)}) // it may have room later
	set(b, "reserve", nil)
	a.mu.Lock()
	a.open = map[string]int{"exec": 2, "terminal": 1}
	a.mu.Unlock()
	fails("s5", "in use: 2 exec, 1 terminal", store.MoveRequest{Until: time.Now().Add(50 * time.Millisecond)})
	if slices.Contains(a.calls, "out") {
		t.Errorf("calls: %v", a.calls)
	}
	set(a, "out", &proto.Error{Code: proto.CodeMoveBusy, Error: "busy"}) // it became so just now
	a.mu.Lock()
	a.open = nil
	a.mu.Unlock()
	fails("s6", "in use", store.MoveRequest{Until: time.Now().Add(50 * time.Millisecond)})
	set(a, "out", nil)

	// With force it goes, open or not; and one that waits goes once it can.
	a.mu.Lock()
	a.open = map[string]int{"exec": 1}
	a.mu.Unlock()
	w.sandbox("s7", "a", proto.StateRunning)
	w.ask(store.MoveRequest{SandboxID: "s7", From: "a", Force: true})
	w.sandbox("s8", "a", proto.StateRunning)
	w.ask(store.MoveRequest{SandboxID: "s8", From: "a"})
	w.until("s7 moved", func() bool { return w.request("s7").State == store.MoveDone })
	w.until("s8 says why it waits", func() bool { return w.request("s8").Note == "in use: 1 exec" })
	a.mu.Lock()
	a.open = nil
	a.mu.Unlock()
	w.until("s8 moved", func() bool { return w.request("s8").State == store.MoveDone })
}

// Whichever call is lost, before or after the node did it: one node has the
// sandbox, and a later try moves it.
func TestMoveCutAtEachStep(t *testing.T) {
	for _, step := range []struct{ node, name string }{{"a", "ask"}, {"b", "reserve"}, {"a", "out"}, {"b", "in"}, {"b", "settle"}, {"a", "settle"}} {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s of %s, done %v", step.name, step.node, done), func(t *testing.T) {
				w := newMoveWorld(t)
				w.sandbox("s1", "a", proto.StateRunning)
				n := w.nodes[step.node]
				if done {
					n.cut = step.name
				} else {
					n.lostBefore = step.name
				}
				w.ask(store.MoveRequest{SandboxID: "s1", From: "a", Until: time.Now().Add(100 * time.Millisecond)})
				w.until("it ended", func() bool { return w.request("s1").State != store.MoveWaiting })
				n.mu.Lock()
				n.cut, n.lostBefore = "", ""
				n.mu.Unlock()
				// What a node was not told it asks.
				w.until("the nodes are in no move", func() bool {
					left := 0
					for id, n := range w.nodes {
						m := n.heartbeat()
						left += len(m)
						w.settleMoves(id, m)
					}
					return left == 0
				})
				at := w.one("s1", proto.StateRunning)
				if want := map[bool]string{true: "b", false: "a"}[w.request("s1").State == store.MoveDone]; at != want {
					t.Errorf("it is on %s, the answer is %+v", at, w.request("s1"))
				}
				if at == "a" {
					w.ask(store.MoveRequest{SandboxID: "s1", From: "a"})
					w.until("it moved", func() bool { return w.request("s1").State == store.MoveDone })
					if at := w.one("s1", proto.StateRunning); at != "b" {
						t.Errorf("it is on %s", at)
					}
				}
			})
		}
	}
}

// Requests that come while a sandbox moves wait, and reach it where it is then:
// those that read the record before, too.
func TestRequestsWaitForAMove(t *testing.T) {
	w := newMoveWorld(t)
	a, b := w.nodes["a"], w.nodes["b"]
	w.sandbox("s1", "a", proto.StateRunning)
	a.block = make(chan struct{})
	w.ask(store.MoveRequest{SandboxID: "s1", From: "a"})
	w.until("out was asked for", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return slices.Contains(a.calls, "out")
	})
	answers := make(chan string, 2)
	go func() {
		rec := w.call(t.Context(), "a", "PUT", "/v1/sandboxes/s1/files?path=/f", "from a client")
		answers <- fmt.Sprint(rec.Code, rec.Body)
	}()
	select {
	case got := <-answers:
		t.Fatalf("answered while it moves: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	close(a.block)
	if got := <-answers; !strings.HasPrefix(got, "200") {
		t.Fatalf("answer: %s", got)
	}
	if len(a.served) != 0 || len(b.served) == 0 || b.served[len(b.served)-1] != "from a client" {
		t.Errorf("a served %q, b %q", a.served, b.served)
	}

	// The node says it, to one who thinks that it is still there.
	w.sandbox("s2", "a", proto.StateRunning)
	a.mu.Lock()
	a.out["s2"], a.block = proto.StateRunning, nil
	delete(a.has, "s2")
	a.mu.Unlock()
	b.mu.Lock()
	b.in["s2"] = proto.StateRunning
	b.mu.Unlock()
	if err := w.st.BeginMove(t.Context(), "s2", "m", "a", "b"); err != nil {
		t.Fatal(err)
	}
	nc, err := w.resolveNode(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("x", 100<<10)
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), "PUT", nc.base+"/internal/v1/sandboxes/s2/guest/files", io.NopCloser(strings.NewReader(body)))
		resp, err := nc.client.Do(req)
		if err != nil {
			answers <- err.Error()
			return
		}
		resp.Body.Close()
		answers <- resp.Status
	}()
	time.Sleep(20 * time.Millisecond)
	if err := w.st.FinishMove(t.Context(), "s2", "m"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // it is on b, which was not told yet
	b.mu.Lock()
	b.has["s2"] = proto.StateRunning
	delete(b.in, "s2")
	b.mu.Unlock()
	if got := <-answers; got != "200 OK" {
		t.Fatalf("answer: %s", got)
	}
	if got := b.served[len(b.served)-1]; got != body {
		t.Errorf("b got %d bytes, want %d", len(got), len(body))
	}
}

// A move whose gateway died is cancelled by the next one, once the lease is over.
func TestMoveOfAGatewayThatIsGone(t *testing.T) {
	w := newMoveWorld(t)
	w.sandbox("s1", "a", proto.StateRunning)
	leases := w.st.(store.LeaseStore)
	if ok, err := leases.AcquireLease(t.Context(), destroyMark("s1"), "dead", 100*time.Millisecond, time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := w.st.BeginMove(t.Context(), "s1", "m", "a", "b"); err != nil {
		t.Fatal(err)
	}
	a, b := w.nodes["a"], w.nodes["b"]
	a.mu.Lock()
	a.out["s1"], a.moves["s1"] = proto.StateRunning, "m"
	delete(a.has, "s1")
	a.mu.Unlock()
	b.mu.Lock()
	b.in["s1"], b.moves["s1"] = proto.StateRunning, "m"
	b.mu.Unlock()
	if err := w.settleReported(t.Context(), "b", "s1", "m"); err != nil {
		t.Fatal(err)
	}
	if _, _, in := b.where("s1"); in == "" {
		t.Fatal("a move that somebody drives was ended")
	}
	if err := w.destroySandbox(t.Context(), store.Sandbox{ID: "s1", NodeID: "a", State: proto.StateRunning}, "user"); !errors.Is(err, errMoving) {
		t.Errorf("a destroy during the move: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := w.endDeadMoves(t.Context()); err != nil {
		t.Fatal(err)
	}
	if at := w.one("s1", proto.StateRunning); at != "a" {
		t.Errorf("it is on %s", at)
	}
}

// Who read the record before the move takes nothing for lost or deleted.
func TestOldRecordsAfterAMove(t *testing.T) {
	w := newMoveWorld(t)
	w.sandbox("s1", "a", proto.StateRunning)
	old, err := w.st.GetSandbox(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	w.ask(store.MoveRequest{SandboxID: "s1", From: "a"})
	w.until("it moved", func() bool { return w.request("s1").State == store.MoveDone })
	w.one("s1", proto.StateRunning)
	w.until("nobody has it", func() bool {
		free, _ := w.st.(store.LeaseStore).AcquireLease(t.Context(), destroyMark("s1"), "test", time.Millisecond, time.Now())
		return free
	})
	time.Sleep(2 * time.Millisecond)
	if lost, err := w.markLost(t.Context(), old, "gone"); lost || err != nil {
		t.Errorf("marked as lost: %v, %v", lost, err)
	}
	if err := w.destroySandbox(t.Context(), old, "timeout"); !errors.Is(err, errMoving) {
		t.Errorf("destroyed with the old record: %v", err)
	}
	if at := w.one("s1", proto.StateRunning); at != "b" {
		t.Errorf("it is on %s", at)
	}
}

// No move while a gateway runs that would look for the sandbox where it was.
func TestNoMovesBesideAnOlderGateway(t *testing.T) {
	w := newMoveWorld(t)
	w.replicaStore = w.st.(store.ReplicaStore)
	now := time.Now().UTC()
	if err := w.replicaStore.RegisterReplica(t.Context(), store.Replica{ID: "old", StartedAt: now, HeartbeatAt: now}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if id, _, err := w.olderReplica(t.Context()); id != "old" || err != nil {
		t.Errorf("%q, %v", id, err)
	}
	if err := w.replicaStore.RegisterReplica(t.Context(), store.Replica{ID: "old", Version: "1", StartedAt: now, HeartbeatAt: now}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if id, other, err := w.olderReplica(t.Context()); id != "" || other != "old" || err != nil {
		t.Errorf("%q, %v", id, err)
	}
}

func TestReplayBody(t *testing.T) {
	small, big := strings.Repeat("s", 1000), strings.Repeat("b", maxReplay+1)
	for _, read := range []int{0, 10, 1000} {
		b := newReplayBody(io.NopCloser(strings.NewReader(small)))
		io.ReadFull(b, make([]byte, read))
		b.Close()
		again := b.again()
		if again == nil {
			t.Fatal("no body")
		}
		if got, err := io.ReadAll(again); string(got) != small || err != nil {
			t.Errorf("after %d: %d bytes, %v", read, len(got), err)
		}
	}
	b := newReplayBody(io.NopCloser(strings.NewReader(big)))
	io.Copy(io.Discard, b)
	b.Close()
	if b.again() != nil {
		t.Error("a body that was not kept is sent again")
	}
}

func TestAdminMoves(t *testing.T) {
	w := newMoveWorld(t)
	for _, id := range []string{"s1", "s2", "s3"} {
		w.sandbox(id, "a", proto.StateRunning)
	}
	s := w.testServer
	s.addAdmin()
	if m := admIn[proto.SandboxMove](s, 202, "POST", "/admin/v1/sandboxes/s1/move", `{"to":"b"}`); m.State != store.MoveWaiting || m.From != "a" || m.To != "b" {
		t.Errorf("%+v", m)
	}
	w.until("s1 moved", func() bool {
		return admIn[proto.SandboxMove](s, 200, "GET", "/admin/v1/sandboxes/s1/move", "").State == store.MoveDone
	})
	if d := admIn[proto.NodeDrain](s, 200, "GET", "/admin/v1/nodes/a/drain", ""); d.Empty || d.Node.Cordoned || len(d.Moves) != 0 {
		t.Errorf("before the drain: %+v", d)
	}
	if d := admIn[proto.NodeDrain](s, 202, "POST", "/admin/v1/nodes/a/drain", `{"timeout_sec":30}`); !d.Node.Cordoned || len(d.Moves) != 2 {
		t.Errorf("the drain: %+v", d)
	}
	w.until("a is empty", func() bool {
		d := admIn[proto.NodeDrain](s, 200, "GET", "/admin/v1/nodes/a/drain", "")
		return d.Empty && len(d.Moves) == 2 && d.Moves[0].State == store.MoveDone && d.Moves[1].State == store.MoveDone
	})

	s.admCode(404, "not_found", "POST", "/admin/v1/nodes/nope/drain", "")
	s.admCode(404, "not_found", "POST", "/admin/v1/sandboxes/nope/move", "")
	s.admCode(404, "not_found", "GET", "/admin/v1/sandboxes/nope/move", "")
	s.admCode(400, "invalid_request", "POST", "/admin/v1/nodes/a/drain", `{"timeout_sec":-1}`)
	s.admCode(400, "invalid_request", "POST", "/admin/v1/nodes/a/drain", `{"nope":1}`)

	// A check doesn't take the place of a move that waits.
	w.nodes["b"].mu.Lock()
	w.nodes["b"].open = map[string]int{"terminal": 1}
	w.nodes["b"].mu.Unlock()
	if m := admIn[proto.SandboxMove](s, 202, "POST", "/admin/v1/sandboxes/s1/move", ""); m.From != "b" {
		t.Errorf("%+v", m)
	}
	s.admCode(409, "conflict", "POST", "/admin/v1/sandboxes/s1/move", `{"check":true}`)
	s.admCode(409, "conflict", "POST", "/admin/v1/nodes/b/drain", `{"check":true}`)
}

// Nothing goes to the node of an owner by a move, nor away from it.
func TestNoMovesToNodesOfOwners(t *testing.T) {
	w := newMoveWorld(t)
	w.node("own", 10, "a")
	fails := func(r store.MoveRequest, note string) {
		t.Helper()
		w.ask(r)
		w.until("it failed", func() bool { return w.request(r.SandboxID).State == store.MoveFailed })
		if got := w.request(r.SandboxID).Note; !strings.Contains(got, note) {
			t.Errorf("%q, want %q", got, note)
		}
		if at := w.one(r.SandboxID, proto.StateRunning); at != r.From {
			t.Errorf("%s is on %s", r.SandboxID, at)
		}
	}
	w.sandbox("s1", "a", proto.StateRunning)
	fails(store.MoveRequest{SandboxID: "s1", From: "a", To: "own"}, "no other node own")
	w.sandbox("s2", "own", proto.StateRunning)
	fails(store.MoveRequest{SandboxID: "s2", From: "own"}, "belongs to an owner")

	s := w.testServer
	s.addAdmin()
	s.admCode(409, "conflict", "POST", "/admin/v1/nodes/own/drain", "")
	if n, _ := w.st.GetNode(t.Context(), "own"); n.Cordoned {
		t.Error("a drain that can't be cordons the node")
	}

	w.nodes["b"].mu.Lock()
	w.nodes["b"].refuse["reserve"] = &proto.Error{Code: proto.CodeMoveUnable, Error: "not me"}
	w.nodes["b"].mu.Unlock()
	fails(store.MoveRequest{SandboxID: "s1", From: "a"}, "not me")
	if calls := w.nodes["own"].calls; len(calls) != 0 {
		t.Errorf("the node of an owner was called: %v", calls)
	}
}

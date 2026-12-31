package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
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

// spaces is a bucket that the nodes of a test share: what each sandbox has there.
type spaces struct {
	mu   sync.Mutex
	has  map[string]int
	page int // ids in one answer
	// calls is what the nodes were asked, in order.
	calls []string
	// at is called before each call, and says how it goes.
	at func(call int, node string) spaceFault
	// refuse: no node deletes anything.
	refuse bool
}

type spaceFault int

const (
	fine      spaceFault = iota
	neverCame            // the call is lost
	half                 // the node dies while it does it
	unheard              // it is done, and the answer is lost
)

func (b *spaces) put(id string, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.has[id] = n
}

func (b *spaces) left() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Sorted(maps.Keys(b.has))
}

func (b *spaces) asked() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	calls := b.calls
	b.calls = nil
	return calls
}

// serve is what the node id does. Only the calls about spaces are there.
func (b *spaces) serve(id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		fault := fine
		if b.at != nil {
			fault = b.at(len(b.calls), id)
		}
		b.calls = append(b.calls, id+" "+r.Method+" "+strings.TrimPrefix(r.URL.Path, "/internal/v1/spaces"))
		if fault == neverCame {
			panic(http.ErrAbortHandler)
		}
		gone, deletes := strings.CutPrefix(r.URL.Path, "/internal/v1/spaces/")
		switch {
		case deletes && b.refuse:
			w.WriteHeader(http.StatusConflict)
		case deletes && r.Method == http.MethodDelete:
			if fault == half && b.has[gone] > 1 {
				b.has[gone]--
			} else {
				delete(b.has, gone)
			}
			if fault != fine {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/internal/v1/spaces":
			if fault != fine {
				panic(http.ErrAbortHandler)
			}
			var out proto.Spaces
			for _, id := range slices.Sorted(maps.Keys(b.has)) {
				if id <= r.URL.Query().Get("after") {
					continue
				}
				if len(out.SandboxIDs) == b.page {
					out.Next = out.SandboxIDs[b.page-1]
					break
				}
				out.SandboxIDs = append(out.SandboxIDs, id)
			}
			json.NewEncoder(w).Encode(out)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

type leftWorld struct {
	*testServer
	st     store.Store
	bucket *spaces
	urls   map[string]string
}

// newLeftWorld has the nodes n1 and n2.
func newLeftWorld(t *testing.T) *leftWorld {
	t.Helper()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w := &leftWorld{newTestServer(t, st, nil), st, &spaces{has: map[string]int{}, page: 2}, map[string]string{}}
	for _, id := range []string{"n1", "n2"} {
		w.node(id, nil)
	}
	return w
}

func (w *leftWorld) node(id string, change func(*store.Node)) {
	w.t.Helper()
	srv := httptest.NewUnstartedServer(w.bucket.serve(id))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	srv.Start()
	w.t.Cleanup(srv.Close)
	now := time.Now().UTC()
	n := store.Node{ID: id, URL: srv.URL, Runtime: "local", State: "ready", LastHeartbeat: now, CreatedAt: now, SnapshotsShared: true, Features: storedFeatures(proto.NodeFeatures)}
	if change != nil {
		change(&n)
	}
	if err := w.st.UpsertNode(w.t.Context(), n); err != nil {
		w.t.Fatal(err)
	}
	w.urls[id] = srv.URL
	w.Server.nodes.put(w.newNodeConn(id, "tok", srv.URL))
}

// another is a second gateway on the same database.
func (w *leftWorld) another() *testServer {
	w.t.Helper()
	s, err := New(Config{Store: w.st, ReaperInterval: -1, Domain: "test.local", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(s.Close)
	for id, u := range w.urls {
		s.nodes.put(s.newNodeConn(id, "tok", u))
	}
	return &testServer{Server: s, t: w.t}
}

// sandbox has a row, on n1, and something in the bucket.
func (w *leftWorld) sandbox(id, state string) {
	w.t.Helper()
	if err := w.st.CreateSandbox(w.t.Context(), store.Sandbox{ID: id, OwnerID: "a", TemplateID: "base", NodeID: "n1", Runtime: "local", State: state,
		APIKeyID: w.keyID("a"), CreatedAt: time.Now().UTC()}); err != nil {
		w.t.Fatal(err)
	}
	w.bucket.put(id, 3)
}

func (w *leftWorld) deleted(ids ...string) {
	w.t.Helper()
	for _, id := range ids {
		w.sandbox(id, proto.StateRunning)
		if err := w.st.DeleteSandbox(w.t.Context(), id); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *leftWorld) lost(id string) {
	w.t.Helper()
	w.sandbox(id, proto.StateRunning)
	if ok, err := w.st.MarkSandboxLost(w.t.Context(), id, "its node is gone"); err != nil || !ok {
		w.t.Fatal(ok, err)
	}
}

// living has one sandbox of each kind that still needs its files, and returns the
// ids with those that the database doesn't know.
func (w *leftWorld) living() []string {
	w.t.Helper()
	ctx := w.t.Context()
	w.sandbox("live", proto.StateRunning)
	w.sandbox("live-sleeps", proto.StateHibernated)
	w.sandbox("live-forked", proto.StateCreating) // a copy that reads fork/
	w.sandbox("live-moves", proto.StateHibernated)
	if err := w.st.BeginMove(ctx, "live-moves", "m1", "n1", "n2"); err != nil {
		w.t.Fatal(err)
	}
	w.sandbox("live-taken", proto.StateHibernated)
	if is, _, err := w.st.SetSleep(ctx, "n1", "live-taken", "rec", 5); is != store.SleepSet || err != nil {
		w.t.Fatal(is, err)
	}
	if err := w.st.BeginTakeover(ctx, "live-taken", "m2", "n1", "n2", "rec", 5); err != nil {
		w.t.Fatal(err)
	}
	w.lost("live-lost")
	w.bucket.put("somebody-elses", 3)
	return []string{"live", "live-forked", "live-lost", "live-moves", "live-sleeps", "live-taken", "somebody-elses"}
}

func (w *leftWorld) left(what string, want []string) {
	w.t.Helper()
	if got := w.bucket.left(); !slices.Equal(got, want) {
		w.t.Fatalf("%s: the bucket has files of %v, want %v", what, got, want)
	}
	w.bucket.mu.Lock()
	defer w.bucket.mu.Unlock()
	for _, id := range want {
		if w.bucket.has[id] != 3 {
			w.t.Fatalf("%s: %s has %d objects of 3", what, id, w.bucket.has[id])
		}
	}
}

// clear is one round of s, as long after the deletions as is needed. reaps says
// whether it may still begin something, nil = always.
func (w *leftWorld) clear(s *testServer, reaps func() bool) {
	w.t.Helper()
	if reaps == nil {
		reaps = func() bool { return true }
	}
	s.clearLeftovers(w.t.Context(), newReaping(reaps), time.Now().Add(time.Minute))
}

// The reaper clears what deleted sandboxes left once the grace is over, and looks at
// the bucket only now and then.
func TestReaperClearsLeftovers(t *testing.T) {
	w := newLeftWorld(t)
	stay := w.living()
	w.deleted("gone1", "gone2", "gone3")
	all := w.bucket.left()
	start := time.Now()
	w.reapExpired(start)
	w.left("right after", all)
	w.reapExpired(start.Add(leftoverGrace - time.Minute))
	w.left("within the grace", all)
	w.bucket.asked()

	w.reapExpired(start.Add(leftoverGrace + time.Minute)) // too soon after the last
	if calls := w.bucket.asked(); len(calls) != 0 {
		t.Fatalf("asked again after two minutes: %v", calls)
	}
	w.reapExpired(start.Add(leftoverGrace + leftoverEvery))
	// The copy that was being made is given up by then: its row was deleted.
	w.left("after the grace", slices.DeleteFunc(stay, func(id string) bool { return id == "live-forked" }))
	for _, c := range w.bucket.asked() {
		if strings.Contains(c, "live") && !strings.Contains(c, "live-forked") || strings.Contains(c, "somebody") {
			t.Errorf("asked to delete: %s", c)
		}
	}
}

// One that is lost with its node keeps its files as long as its row says so, and
// then they go: the row of the lost first, by itself, and its files after the grace.
func TestLeftoversOfALostSandbox(t *testing.T) {
	w := newLeftWorld(t)
	w.lost("lost")
	now := time.Now()
	w.reapExpired(now.Add(lostRetention - time.Minute))
	w.left("lost, and still to be seen", []string{"lost"})
	if _, err := w.st.GetSandbox(t.Context(), "lost"); err != nil {
		t.Fatal(err)
	}
	w.reapExpired(now.Add(lostRetention + leftoverEvery))
	if _, err := w.st.GetSandbox(t.Context(), "lost"); err != store.ErrNotFound {
		t.Fatalf("the row is still there: %v", err)
	}
	w.reapExpired(now.Add(lostRetention + 2*leftoverEvery))
	w.left("its row is gone", nil)
}

// Every call of a round goes wrong in every way: it never arrives, the node dies in
// the middle of it, or its answer is lost, and all that follows fails too. Nothing of
// a living sandbox is touched, and the next round, of another gateway, ends it.
func TestLeftoversCutAtEveryStep(t *testing.T) {
	for name, fault := range map[string]spaceFault{"never came": neverCame, "half done": half, "answer lost": unheard} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			for cut := 0; ; cut++ {
				w := newLeftWorld(t)
				stay := w.living()
				w.deleted("gone1", "gone2", "gone3")
				w.bucket.at = func(call int, _ string) spaceFault {
					switch {
					case call < cut:
						return fine
					case call == cut:
						return fault
					}
					return neverCame
				}
				w.clear(w.testServer, nil)
				calls := len(w.bucket.asked())
				w.bucket.mu.Lock()
				w.bucket.at = nil
				for _, id := range stay {
					if w.bucket.has[id] != 3 {
						t.Errorf("cut at %d: %s has %d objects of 3", cut, id, w.bucket.has[id])
					}
				}
				w.bucket.mu.Unlock()
				w.clear(w.another(), nil)
				w.left("the next round", stay)
				if calls <= cut { // it was not cut
					if cut < 6 {
						t.Fatalf("a round has only %d calls", cut)
					}
					return
				}
			}
		})
	}
}

// A gateway that no longer reaps begins nothing more, wherever it was, and the one
// that does now ends it. A row deleted meanwhile is only for the next rounds.
func TestLeftoversWhenAnotherGatewayLeads(t *testing.T) {
	for at := range 4 {
		w := newLeftWorld(t)
		stay := w.living()
		w.deleted("gone1", "gone2", "gone3")
		asks := 0
		w.clear(w.testServer, func() bool { asks++; return asks <= at })
		if got := len(w.bucket.left()); got != len(stay)+3-min(at, 3) {
			t.Fatalf("it lost the lead after %d deletions, and %d are left", at, got-len(stay))
		}
		w.clear(w.another(), nil)
		w.left("the next one", stay)
	}
}

// Two that both believe to lead, at the same time.
func TestLeftoversByTwoGateways(t *testing.T) {
	w := newLeftWorld(t)
	stay := w.living()
	for i := range 20 {
		w.deleted(fmt.Sprint("gone", i))
	}
	var wg sync.WaitGroup
	for _, s := range []*testServer{w.testServer, w.another()} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.clearLeftovers(context.Background(), newReaping(func() bool { return true }), time.Now().Add(time.Minute))
		}()
	}
	wg.Wait()
	w.left("both are done", stay)
}

// A node that was cut off writes after everything was cleared: the next round takes
// that too, and what is not deleted keeps all that is written.
func TestLeftoversOfALateWrite(t *testing.T) {
	w := newLeftWorld(t)
	stay := w.living()
	w.deleted("gone")
	w.clear(w.testServer, nil)
	w.left("the first round", stay)
	w.bucket.put("gone", 1)
	w.clear(w.testServer, nil)
	w.left("after the late write", stay)
}

// Only nodes that have the bucket of the server are asked, and another one if the
// first can't.
func TestLeftoversAsksOnlyWhoShares(t *testing.T) {
	w := newLeftWorld(t)
	w.node("own", func(n *store.Node) { n.OwnerID = "a" })
	w.node("disk", func(n *store.Node) { n.SnapshotsShared = false })
	w.node("older", func(n *store.Node) { n.Features = storedFeatures([]string{proto.NodeFeatureSleeps}) })
	w.node("revoked", func(n *store.Node) { n.State = "revoked" })
	w.deleted("gone")
	for _, broken := range []string{"n1", "n2"} {
		for range 8 { // the order is random
			w.bucket.put("gone", 3)
			w.bucket.at = func(_ int, node string) spaceFault {
				if node == broken {
					return neverCame
				}
				return fine
			}
			w.clear(w.testServer, nil)
			w.left(broken+" can't", nil)
		}
	}
	for _, c := range w.bucket.asked() {
		if node, _, _ := strings.Cut(c, " "); node != "n1" && node != "n2" {
			t.Errorf("asked: %s", c)
		}
	}
}

// After a start no node is connected yet: the next round of the reaper tries again, and
// not only in an hour.
func TestLeftoversWithoutANode(t *testing.T) {
	w := newLeftWorld(t)
	w.deleted("gone")
	early, err := New(Config{Store: w.st, ReaperInterval: -1, Domain: "test.local", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(early.Close)
	for _, id := range []string{"n1", "n2"} { // in tunnel mode there is nothing to dial
		w.node(id, func(n *store.Node) { n.URL = "" })
	}
	now := time.Now().Add(leftoverGrace + time.Minute)
	early.reapExpired(now)
	w.left("no node is connected", []string{"gone"})
	early.nodes.put(early.newNodeConn("n2", "tok", w.urls["n2"]))
	w.bucket.at = func(int, string) spaceFault { return neverCame }
	early.reapExpired(now)
	w.left("the one that is does not answer", []string{"gone"})
	w.bucket.at = nil
	w.bucket.asked()
	early.reapExpired(now.Add(time.Second))
	w.left("it does", nil)
	if calls := w.bucket.asked(); len(calls) != 2 {
		t.Errorf("%v", calls)
	}
	early.reapExpired(now.Add(2 * time.Second))
	if calls := w.bucket.asked(); len(calls) != 0 {
		t.Errorf("and again: %v", calls)
	}
}

// Some can't be deleted, more than the round puts up with. The others go sooner or
// later, and a node that refuses each is not asked about all of them.
func TestLeftoversThatStay(t *testing.T) {
	w := newLeftWorld(t)
	w.bucket.page = 100
	for i := range 30 {
		w.deleted(fmt.Sprint("gone", i))
	}
	all := w.bucket.left()
	w.bucket.refuse = true
	w.clear(w.testServer, nil)
	if calls := w.bucket.asked(); len(calls) > 2*(leftoverFails+1) {
		t.Fatalf("%d calls to nodes that refuse", len(calls))
	}
	w.left("nothing was deleted", all)
	w.bucket.mu.Lock()
	w.bucket.refuse = false
	w.bucket.mu.Unlock()
	w.clear(w.testServer, nil)
	w.left("they don't refuse any more", nil)
}

// What the design rests on: the grace outlasts whatever may still read the files of a
// deleted sandbox, and the row outlasts the grace even with the shortest history.
func TestLeftoverGrace(t *testing.T) {
	if leftoverGrace < 2*(createTimeout+createGrace) || leftoverGrace <= snapshotKeysKept {
		t.Errorf("%v is not enough for a fork that takes %v", leftoverGrace, createTimeout+createGrace)
	}
	const leastHistory = 24 * time.Hour // minHistoryRetention in internal/app
	if leftoverGrace+3*leftoverEvery > leastHistory {
		t.Errorf("%v and a round each %v: the row may be gone before", leftoverGrace, leftoverEvery)
	}
}

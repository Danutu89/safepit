package gateway

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// lossStore says how many sandboxes are being marked as lost at a time.
type lossStore struct {
	*store.Memory
	mark func(id string) error // before each

	mu        sync.Mutex
	now, most int
}

func (s *lossStore) MarkSandboxLost(ctx context.Context, id, reason string, evs ...store.Event) (bool, error) {
	s.mu.Lock()
	s.now++
	s.most = max(s.most, s.now)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.now--
	}()
	if err := s.mark(id); err != nil {
		return false, err
	}
	return s.Memory.MarkSandboxLost(ctx, id, reason, evs...)
}

func (s *testServer) lostOf(ids []string) (n int) {
	for _, id := range ids {
		if s.stateOf(id) == proto.StateLost {
			n++
		}
	}
	return n
}

// addMany adds n running sandboxes of node.
func (s *testServer) addMany(node string, n int) (ids []string) {
	s.t.Helper()
	for i := range n {
		id := fmt.Sprintf("%s-%02d", node, i)
		if err := s.cfg.Store.CreateSandbox(s.t.Context(), store.Sandbox{ID: id, OwnerID: "a", TemplateID: "base", NodeID: node, Runtime: "local", State: proto.StateRunning}); err != nil {
			s.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// Nodes that lost many sandboxes: they are marked several at a time, but never
// more than lostAtOnce of all nodes together. What is being deleted stays as it
// is.
func TestManyLostAtOnce(t *testing.T) {
	full, second := make(chan struct{}), make(chan struct{})
	st := &lossStore{Memory: store.NewMemory()}
	st.mark = func(string) error {
		st.mu.Lock()
		if st.now == lostAtOnce && full != nil {
			close(full)
			full = nil
		}
		st.mu.Unlock()
		select {
		case <-second:
			time.Sleep(time.Millisecond) // for one too many to come
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("they are not marked together")
		}
	}
	wait := full
	s := newTestServer(t, st, nil)
	node := s.addNode(heldNode(holds()))
	s.nodes.put(newNodeConn("n2", "node-token-1", node.URL))
	ids := append(s.addMany("n1", 30), s.addMany("n2", 30)...)
	if _, err := st.AcquireLease(t.Context(), destroyMark("n1-05"), markDestroy, time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for _, id := range []string{"n1", "n2"} {
		go func() { errs <- s.checkHeld(t.Context(), id, nil, nil) }()
	}
	select {
	case <-wait:
	case err := <-errs:
		t.Fatal("one is done before the others began: ", err)
	}
	close(second)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if st.most != lostAtOnce {
		t.Errorf("%d at a time, want %d", st.most, lostAtOnce)
	}
	if n := s.lostOf(ids); n != 59 || s.stateOf("n1-05") != proto.StateRunning {
		t.Errorf("%d are lost, want all 59 but the one that is being deleted, which is %s", n, s.stateOf("n1-05"))
	}
	for _, id := range ids {
		if got := s.usageKinds(id); id != "n1-05" && !slices.Equal(got, []string{"lost"}) {
			t.Errorf("%s: usage %v, want one loss", id, got)
		}
	}
	if len(s.lostPlaces) != 0 {
		t.Errorf("%d places are still taken", len(s.lostPlaces))
	}
}

// An error ends the round, as the store may be away; the next one does the rest.
func TestManyLostAfterAnError(t *testing.T) {
	broken := errors.New("the store is away")
	st := &lossStore{Memory: store.NewMemory()}
	var asked []string
	st.mark = func(id string) error {
		st.mu.Lock()
		defer st.mu.Unlock()
		asked = append(asked, id)
		if len(asked) == 4 { // whichever it is: the store has them in no order
			return broken
		}
		return nil
	}
	s := newTestServer(t, st, nil)
	s.addNode(heldNode(holds()))
	ids := s.addMany("n1", 100)
	if err := s.checkHeld(t.Context(), "n1", nil, nil); !errors.Is(err, broken) {
		t.Fatalf("%v, want %v", err, broken)
	}
	if n := s.lostOf(ids); n != len(asked)-1 || n > 90 {
		t.Errorf("%d are lost after %d attempts, of which one failed", n, len(asked))
	}
	st.mark = func(string) error { return nil }
	if err := s.checkHeld(t.Context(), "n1", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := s.lostOf(ids); n != len(ids) {
		t.Errorf("%d of %d are lost", n, len(ids))
	}
}

// Two replicas that check the same node at the same time tell each loss once.
func TestManyLostWithTwoReplicas(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, other := newTestServer(t, st, nil), newTestServer(t, st, nil)
	if n := cap(s.lostPlaces); n != 1 {
		t.Errorf("%d are marked at a time with SQLite, which has one connection", n)
	}
	s.addAdmin() // so that events are recorded
	node := s.addNode(heldNode(holds()))
	other.nodes.put(newNodeConn("n1", "node-token-1", node.URL))
	ids := s.addMany("n1", 40)
	var wg sync.WaitGroup
	for _, r := range []*testServer{s, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// One may find that the other one has some of them in its hands, and
			// leaves those.
			if err := r.checkHeld(t.Context(), "n1", nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := s.lostOf(ids); n != len(ids) {
		t.Errorf("%d of %d are lost", n, len(ids))
	}
	page, err := st.ListEvents(t.Context(), store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	told := map[string]int{}
	for _, e := range page.Events {
		told[e.SandboxID]++
	}
	for _, id := range ids {
		if got := s.usageKinds(id); !slices.Equal(got, []string{"lost"}) || told[id] != 1 {
			t.Errorf("%s: usage %v and %d events, want one each", id, got, told[id])
		}
	}
}

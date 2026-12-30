package node

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// countStore counts what the node asks of its snapshot store.
type countStore struct {
	snapshot.SnapshotStore
	puts, bytes, lists, listed atomic.Int64
}

func (s *countStore) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	n, err := s.SnapshotStore.Put(ctx, key, r)
	s.puts.Add(1)
	s.bytes.Add(n)
	return n, err
}

// Link and LocalPath let a runtime give the store its files, which writes
// nothing.
func (s *countStore) Link(key, path string) error {
	return s.SnapshotStore.(snapshot.Linker).Link(key, path)
}

func (s *countStore) LocalPath(key string) (string, error) {
	return s.SnapshotStore.(snapshot.LocalPather).LocalPath(key)
}

func (s *countStore) List(ctx context.Context, prefix string) ([]snapshot.Info, error) {
	in, err := s.SnapshotStore.List(ctx, prefix)
	s.lists.Add(1)
	s.listed.Add(int64(len(in)))
	return in, err
}

// The regression guard for the node: how often it goes to the snapshot store,
// how much of a sandbox's data it writes there, and how many connections into
// the sandbox a request opens. Counts, never time, so it can't be flaky. The
// numbers are ceilings: lower them with the change that makes an operation
// cheaper, raise one only with the reason in the commit.
func TestNodeBudget(t *testing.T) {
	const data = 1 << 20 // what a snapshot of the test's sandbox holds
	n, rt := newMoveNode(t, Config{HibernateAfter: time.Nanosecond})
	st := &countStore{SnapshotStore: n.cfg.Snapshots}
	n.cfg.Snapshots = st
	rt.onSnapshot = func(ctx context.Context, id, prefix string) error {
		_, err := st.Put(ctx, prefix+"data.bin", strings.NewReader(strings.Repeat("x", data)))
		return err
	}
	var dials atomic.Int64
	rt.onDial = func(string) { dials.Add(1) }
	ctx := context.Background()
	h := n.Handler()

	for i := range 5 { // sandboxes that have nothing to do with the operation
		id := fmt.Sprintf("other%d", i)
		mustCreate(t, n, id)
		hibernate(t, n, id)
	}
	exec := func(id string) error {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/internal/v1/sandboxes/"+id+"/guest/v1/exec", strings.NewReader(`{"cmd":["true"]}`))
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			return fmt.Errorf("status %d: %s", w.Code, w.Body)
		}
		return nil
	}

	ops := []struct {
		name  string
		puts  int64 // blobs written: the data, the runtime's state and the manifest
		data  int64 // times the sandbox's data is written
		lists int64 // each of one prefix
		dials int64
		run   func() error
	}{
		{"create", 0, 0, 0, 1, func() error { mustCreate(t, n, "sb1"); return nil }},
		{"exec", 0, 0, 0, 0, func() error { return exec("sb1") }},
		{"exec again", 0, 0, 0, 0, func() error { return exec("sb1") }},
		// No server listens on the port: what counts is the connection made to ask.
		{"preview", 0, 0, 0, 1, func() error {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/internal/v1/sandboxes/sb1/preview/1/", nil))
			return nil
		}},
		{"fork", 3, 1, 1, 1, func() error { _, err := n.Fork(ctx, "sb1", "sb2"); return err }},
		{"second fork", 3, 1, 1, 1, func() error { _, err := n.Fork(ctx, "sb1", "sb3"); return err }},
		// The runtime gives the store the sandbox's own files: the node
		// writes the manifest. The listing is for the size of what sleeps, which
		// counts towards the storage of its owner.
		{"hibernate", 1, 0, 1, 0, func() error {
			rt.writeDisk(t, "sb1", strings.Repeat("x", data))
			hibernate(t, n, "sb1")
			return nil
		}},
		{"wake", 0, 0, 0, 1, func() error { _, err := n.Resume(ctx, "sb1"); return err }},
		{"destroy", 0, 0, 1, 0, func() error { return n.Destroy(ctx, "sb1") }},
	}
	for _, op := range ops {
		p, b, l, d := st.puts.Load(), st.bytes.Load(), st.lists.Load(), dials.Load()
		if err := op.run(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		p, b, l, d = st.puts.Load()-p, st.bytes.Load()-b, st.lists.Load()-l, dials.Load()-d
		t.Logf("%-12s %d blobs, %d bytes, %d listings, %d connections", op.name, p, b, l, d)
		if p > op.puts {
			t.Errorf("%s writes %d blobs, more than its budget of %d", op.name, p, op.puts)
		}
		if most := op.data*data + 4<<10; b > most {
			t.Errorf("%s writes %d bytes to the store, more than its budget of %d", op.name, b, most)
		}
		if l > op.lists {
			t.Errorf("%s lists the store %d times, more than its budget of %d", op.name, l, op.lists)
		}
		if d > op.dials {
			t.Errorf("%s opens %d connections into the sandbox, more than its budget of %d", op.name, d, op.dials)
		}
	}
}

package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not within 20 s: ", what)
		}
	}
}

func mustEnter(t *testing.T, g *store.OwnerGate, owner string) (leave func()) {
	t.Helper()
	leave, err := g.Enter(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	return leave
}

func TestOwnerGate(t *testing.T) {
	g := &store.OwnerGate{}
	var in []func()
	for range store.OwnerConns {
		in = append(in, mustEnter(t, g, "o"))
	}
	mustEnter(t, g, "other")() // waits for nobody
	if l := g.Now(); len(l) != 1 {
		t.Fatalf("who left is still there: %v", l)
	}

	// One after the other, so that it is known who came first.
	const n = 20
	var mu sync.Mutex
	var order, want []int
	var wg sync.WaitGroup
	gone, cancel := context.WithCancel(t.Context())
	for i := range n {
		ctx := t.Context()
		if i%4 == 1 {
			ctx = gone
		} else {
			want = append(want, i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			leave, err := g.Enter(ctx, "o")
			if ctx == gone {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("%d: %v, want canceled", i, err)
				}
				return
			}
			if err != nil {
				t.Errorf("%d: %v", i, err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			leave()
		}()
		until(t, "it waits", func() bool { return g.Now()["o"] == store.OwnerConns+i+1 })
		time.Sleep(2 * time.Millisecond) // from the count to the channel
	}
	cancel() // they leave while nobody else moves
	until(t, "the cancelled ones left", func() bool { return g.Now()["o"] == store.OwnerConns+len(want) })
	if len(order) != 0 {
		t.Fatalf("%v came in past those who were there", order)
	}
	in[0]() // one place: they go through it one by one
	until(t, "all went through", func() bool { return g.Now()["o"] == store.OwnerConns-1 })
	wg.Wait()
	if !slices.Equal(order, want) {
		t.Errorf("they came in as %v, want %v", order, want)
	}
	for _, leave := range in[1:] {
		leave()
	}
	if l := g.Now(); len(l) != 0 {
		t.Errorf("left behind: %v", l)
	}
}

// Never more than ownerConns of one owner at a time, however they come and go.
func TestOwnerGateBounds(t *testing.T) {
	g := &store.OwnerGate{}
	var mu sync.Mutex
	in, most := map[string]int{}, 0
	var wg sync.WaitGroup
	for i := range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if i%3 == 0 {
				time.AfterFunc(time.Duration(i)*10*time.Microsecond, cancel)
			}
			owner := fmt.Sprint(i % 5)
			leave, err := g.Enter(ctx, owner)
			if err != nil {
				return
			}
			mu.Lock()
			in[owner]++
			most = max(most, in[owner])
			mu.Unlock()
			time.Sleep(50 * time.Microsecond)
			mu.Lock()
			in[owner]--
			mu.Unlock()
			leave()
		}()
	}
	wg.Wait()
	if most > store.OwnerConns {
		t.Errorf("%d of one owner at once, want %d", most, store.OwnerConns)
	}
	if l := g.Now(); len(l) != 0 {
		t.Errorf("left behind: %v", l)
	}
}

// openGateway is one more gateway on the database of dsn.
func openGateway(t *testing.T, dsn string) *store.SQL {
	t.Helper()
	st, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func newOf(owner, id string) store.Sandbox {
	return store.Sandbox{ID: id, OwnerID: owner, TemplateID: "base", Runtime: "local", State: "creating", CreatedAt: time.Now().UTC()}
}

func waitingOf(owner, id string) store.QueuedSandbox {
	return store.QueuedSandbox{Sandbox: newOf(owner, id), ExpiresAt: time.Now().Add(time.Hour)}
}

// What waits for the lock of one owner keeps at most ownerConns connections
// from the others, however much of it there is.
func TestPostgresOneOwnerLeavesConnections(t *testing.T) {
	const n = 100
	full := store.Quota{Owner: 1}
	queued := func(t *testing.T, st *store.SQL) {
		if err := st.CreateSandbox(t.Context(), newOf("o", "first")); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if ok, err := st.EnqueueSandbox(t.Context(), waitingOf("o", fmt.Sprint("s", i)), full); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	snapshot := func(i int, state string) store.Snapshot {
		return store.Snapshot{ID: fmt.Sprint("snap", i), OwnerID: "o", Name: fmt.Sprint("n", i), TemplateID: "base", State: state}
	}
	for _, c := range []struct {
		name   string
		before func(*testing.T, *store.SQL)
		do     func(ctx context.Context, st *store.SQL, i int) error
	}{
		{"create", nil, func(ctx context.Context, st *store.SQL, i int) error {
			return st.CreateSandboxWithQuota(ctx, newOf("o", fmt.Sprint("s", i)), store.Quota{Owner: n})
		}},
		{"enqueue", func(t *testing.T, st *store.SQL) {
			if err := st.CreateSandbox(t.Context(), newOf("o", "first")); err != nil {
				t.Fatal(err)
			}
		}, func(ctx context.Context, st *store.SQL, i int) error {
			_, err := st.EnqueueSandbox(ctx, waitingOf("o", fmt.Sprint("s", i)), full)
			return err
		}},
		{"leave the queue", queued, func(ctx context.Context, st *store.SQL, i int) error {
			return st.EndQueued(ctx, fmt.Sprint("s", i), "")
		}},
		{"started", nil, func(ctx context.Context, st *store.SQL, i int) error {
			if err := st.StartedQueued(ctx, "claim", newOf("o", fmt.Sprint("s", i))); !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%w, want not found", err)
			}
			return nil
		}},
		{"snapshot", nil, func(ctx context.Context, st *store.SQL, i int) error {
			return st.CreateSnapshot(ctx, snapshot(i, "creating"), 0)
		}},
		{"snapshot ready", func(t *testing.T, st *store.SQL) {
			for i := range n {
				if err := st.CreateSnapshot(t.Context(), snapshot(i, "creating"), 0); err != nil {
					t.Fatal(err)
				}
			}
		}, func(ctx context.Context, st *store.SQL, i int) error {
			return st.FinishSnapshot(ctx, snapshot(i, "ready"))
		}},
		{"limits", nil, func(ctx context.Context, st *store.SQL, i int) error {
			_, err := st.SetOwner(ctx, "o", store.OwnerChange{})
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			dsn := postgresSchema(t)
			st, other := openGateway(t, dsn), openGateway(t, dsn)
			if err := st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
				t.Fatal(err)
			}
			if c.before != nil {
				c.before(t, st)
			}
			release, err := store.HoldOwner(ctx, other, "o")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			errs := make(chan error, n)
			for i := range n {
				go func() { errs <- c.do(ctx, st, i) }()
			}
			until(t, "all are there", func() bool { return store.OwnersAtGate(st)["o"] == n })
			if used := store.ConnsInUse(st); used > store.OwnerConns {
				t.Errorf("they use %d connections, want at most %d", used, store.OwnerConns)
			}
			soon, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := st.CreateSandboxWithQuota(soon, newOf("somebody else", "theirs"), store.Quota{Owner: 1}); err != nil {
				t.Errorf("somebody else: %v", err)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			for range n {
				if err := <-errs; err != nil {
					t.Error(err)
				}
			}
			if l := store.OwnersAtGate(st); len(l) != 0 {
				t.Errorf("left behind: %v", l)
			}
		})
	}
}

// Who gives up while the lock is taken leaves at once and has made nothing.
func TestPostgresCreatesGivenUp(t *testing.T) {
	ctx := t.Context()
	dsn := postgresSchema(t)
	st, other := openGateway(t, dsn), openGateway(t, dsn)
	if err := st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	release, err := store.HoldOwner(ctx, other, "o")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const n = 60
	gone, cancel := context.WithCancel(ctx)
	kept, given := make(chan error, n), make(chan error, n)
	for i := range n {
		go func() {
			if i%2 == 0 {
				given <- st.CreateSandboxWithQuota(gone, newOf("o", fmt.Sprint("s", i)), store.Quota{})
			} else {
				kept <- st.CreateSandboxWithQuota(ctx, newOf("o", fmt.Sprint("s", i)), store.Quota{})
			}
		}()
	}
	until(t, "all are there", func() bool { return store.OwnersAtGate(st)["o"] == n })
	cancel()
	for range n / 2 { // the lock is still taken
		if err := <-given; err == nil {
			t.Error("made, though its caller had gone")
		}
	}
	until(t, "they left", func() bool { return store.OwnersAtGate(st)["o"] == n/2 })
	if err := release(); err != nil {
		t.Fatal(err)
	}
	for range n / 2 {
		if err := <-kept; err != nil {
			t.Error(err)
		}
	}
	live, err := st.ListSandboxes(ctx, "o")
	if err != nil || len(live) != n/2 {
		t.Errorf("%d sandboxes, %v; want %d", len(live), err, n/2)
	}
	if l := store.OwnersAtGate(st); len(l) != 0 {
		t.Errorf("left behind: %v", l)
	}
}

// The gate is of one process; the limit is of all of them.
func TestPostgresLimitAcrossGateways(t *testing.T) {
	ctx := t.Context()
	dsn := postgresSchema(t)
	gws := []*store.SQL{openGateway(t, dsn), openGateway(t, dsn)}
	if err := gws[0].UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	const limit, n = 50, 200
	errs := make(chan error, n)
	for i := range n {
		go func() {
			errs <- gws[i%2].CreateSandboxWithQuota(ctx, newOf("o", fmt.Sprint("s", i)), store.Quota{Owner: limit})
		}()
	}
	made := 0
	for range n {
		if err := <-errs; err == nil {
			made++
		} else if !errors.Is(err, store.ErrQuotaExceeded) {
			t.Error(err)
		}
	}
	live, err := gws[0].ListSandboxes(ctx, "o")
	if err != nil || len(live) != limit || made != limit {
		t.Errorf("%d made and %d there, %v; want %d", made, len(live), err, limit)
	}
}

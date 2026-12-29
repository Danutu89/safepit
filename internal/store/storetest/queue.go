package storetest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func waiting(id, owner, key string, until time.Time) store.QueuedSandbox {
	sb := store.Sandbox{ID: id, OwnerID: owner, APIKeyID: key, TemplateID: "t1", State: store.StateQueued, Name: "n " + id,
		Metadata: map[string]string{"a": "b"}, CreatedAt: us(time.Now()), VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}
	return store.QueuedSandbox{Sandbox: sb, ExpiresAt: until, Request: "request of " + id}
}

func queueIDs(t *testing.T, st store.Store, owner string) string {
	t.Helper()
	l, err := st.ListQueued(t.Context(), owner)
	must(t, err)
	var ids []string
	for _, w := range l {
		if w.Request != "" {
			t.Fatalf("a list has the request of %s", w.Sandbox.ID)
		}
		id := w.Sandbox.ID
		if w.Placed {
			id += "*"
		}
		ids = append(ids, id)
	}
	return strings.Join(ids, " ")
}

func testQueue(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	must(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm1", Hash: "ah", CreatedAt: now}))
	later, soon := now.Add(time.Hour), now.Add(time.Minute)
	q := store.Quota{Owner: 2, Key: 1}
	add := func(id, key string, q store.Quota, want bool) {
		t.Helper()
		got, err := st.EnqueueSandbox(ctx, waiting(id, "o1", key, later), q, store.Event{ID: "q" + id, Type: "sandbox.queued", OwnerID: "o1", SandboxID: id, At: now, Data: "{}"})
		must(t, err)
		if got != want {
			t.Fatalf("%s waits: %v", id, got)
		}
	}
	live := func(id, key string) store.Sandbox {
		sb := ownedSandbox(id, "o1")
		sb.APIKeyID = key
		return sb
	}
	queue := func(want string) {
		t.Helper()
		if got := queueIDs(t, st, "o1"); got != want {
			t.Fatalf("the queue is %q, want %q", got, want)
		}
	}

	add("free", "k1", q, false) // there is a place
	queue("")
	must(t, st.CreateSandbox(ctx, live("s1", "k1")))
	add("w1", "k1", q, true)                     // its key has no place
	add("w2", "k2", q, false)                    // which holds back nobody else
	add("w2", "k2", store.Quota{Owner: 1}, true) // now the owner has none
	add("w3", "k3", q, true)                     // and there would be one, but w2 came first
	if _, err := st.GetQueued(ctx, "none"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	w, err := st.GetQueued(ctx, "w1")
	must(t, err)
	if w.Sandbox.Name != "n w1" || w.Sandbox.Metadata["a"] != "b" || w.Sandbox.State != store.StateQueued || !w.ExpiresAt.Equal(later) || w.Request != "" || w.KeyMax != 1 || w.Placed {
		t.Fatalf("%+v", w)
	}
	queue("w1 w2 w3")
	if u, err := st.UseOfOwner(ctx, "o1"); err != nil || u.Sandboxes != 1 || u.Queued != 3 {
		t.Fatalf("%+v %v", u, err)
	}
	if n, err := st.LiveSandboxes(ctx, "o1"); err != nil || len(n) != 1 || n["k1"] != 1 {
		t.Fatalf("%v %v", n, err)
	}

	// One at a time looks for a place, and a claim runs out.
	c, err := st.ClaimQueued(ctx, "w2", "c1", now, soon)
	must(t, err)
	if c.Request != "request of w2" || c.Sandbox.ID != "w2" {
		t.Fatalf("%+v", c)
	}
	for _, id := range []string{"w2", "w3"} {
		_, err = st.ClaimQueued(ctx, id, "c2", now, soon)
		wantConflict(t, err)
	}
	wantNotFound(t, st.RenewQueued(ctx, "w2", "c2", later))
	must(t, st.RenewQueued(ctx, "w2", "c1", now.Add(2*time.Minute)))
	_, err = st.ClaimQueued(ctx, "w2", "c2", now.Add(90*time.Second), later)
	wantConflict(t, err)
	_, err = st.ClaimQueued(ctx, "w2", "c3", now.Add(3*time.Minute), now.Add(4*time.Minute))
	must(t, err)

	// A place, within the quota.
	sb := live("w2", "k2")
	sb.State = "creating"
	wantNotFound(t, st.PlaceQueued(ctx, "c1", sb, q))
	if err := st.PlaceQueued(ctx, "c3", sb, store.Quota{Owner: 1}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatal(err)
	}
	queue("w1 w2 w3")
	must(t, st.PlaceQueued(ctx, "c3", sb, q))
	wantNotFound(t, st.PlaceQueued(ctx, "c3", sb, q))
	queue("w1 w2* w3")
	if u, _ := st.UseOfOwner(ctx, "o1"); u.Sandboxes != 2 || u.Queued != 2 {
		t.Fatalf("%+v", u)
	}
	wantConflict(t, st.EndQueued(ctx, "w2", "")) // it is a sandbox now
	_, err = st.ClaimQueued(ctx, "w1", "c4", now.Add(3*time.Minute), later)
	must(t, err) // a placed one is in nobody's way

	// Its gateway is gone: it goes back, as if it had never had a place.
	_, err = st.ClaimQueued(ctx, "w2", "c5", now.Add(3*time.Minute), later)
	wantConflict(t, err)
	_, err = st.ClaimQueued(ctx, "w2", "c5", now.Add(5*time.Minute), later)
	must(t, err)
	wantNotFound(t, st.RequeueSandbox(ctx, "w2", "c3", nil, true))
	wantConflict(t, st.StartedQueued(ctx, "c3", sb))
	must(t, st.RequeueSandbox(ctx, "w2", "c5", &soon, true))
	if _, err := st.GetSandbox(ctx, "w2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if w, err = st.GetQueued(ctx, "w2"); err != nil || w.Attempts != 1 || w.RetryAt == nil || !w.RetryAt.Equal(soon) || w.Claim != "" || w.Placed {
		t.Fatalf("%+v %v", w, err)
	}
	must(t, st.RequeueSandbox(ctx, "w1", "c4", nil, false))
	queue("w1 w2 w3")

	// It starts.
	_, err = st.ClaimQueued(ctx, "w2", "c6", now, later)
	must(t, err)
	must(t, st.PlaceQueued(ctx, "c6", sb, q))
	sb.State = "running"
	must(t, st.StartedQueued(ctx, "c6", sb, event("started", "w2", "running")))
	wantConflict(t, st.StartedQueued(ctx, "c6", sb))
	if got, err := st.GetSandbox(ctx, "w2"); err != nil || got.State != "running" || got.ToldState != "running" {
		t.Fatalf("%+v %v", got, err)
	}
	queue("w1 w3")

	// Deleted, while it waits and while it starts.
	must(t, st.DeleteSandbox(ctx, "s1"))
	_, err = st.ClaimQueued(ctx, "w1", "c7", now, later)
	must(t, err)
	must(t, st.EndQueued(ctx, "w1", "", event("ended", "w1", "destroyed")))
	wantNotFound(t, st.EndQueued(ctx, "w1", ""))
	wantNotFound(t, st.PlaceQueued(ctx, "c7", live("w1", "k1"), q))
	_, err = st.ClaimQueued(ctx, "w3", "c8", now, later)
	must(t, err)
	w3 := live("w3", "k3")
	w3.State = "creating"
	must(t, st.PlaceQueued(ctx, "c8", w3, q))
	must(t, st.DeleteSandbox(ctx, "w3"))
	wantNotFound(t, st.StartedQueued(ctx, "c8", w3))
	queue("")

	// Whoever has the claim can end one that has its place.
	add("w4", "k2", q, true)
	_, err = st.ClaimQueued(ctx, "w4", "c9", now, later)
	must(t, err)
	must(t, st.PlaceQueued(ctx, "c9", live("w4", "k2"), store.Quota{}))
	wantNotFound(t, st.EndQueued(ctx, "w4", "c8"))
	must(t, st.EndQueued(ctx, "w4", "c9"))
	if _, err := st.GetSandbox(ctx, "w4"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	p, err := st.ListEvents(ctx, store.EventQuery{After: -1, Limit: 100})
	must(t, err)
	if got := pageIDs(p); got != "qw1 qw2 qw3 started ended qw4" {
		t.Fatalf("events %q", got)
	}
}

// A suspension stops the queue, and its time.
func testQueueOfASuspendedOwner(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	full := store.Quota{Owner: 1}
	must(t, st.CreateSandbox(ctx, ownedSandbox("s1", "o")))
	if ok, err := st.EnqueueSandbox(ctx, waiting("w1", "o", "", now.Add(time.Hour)), full); err != nil || !ok {
		t.Fatal(ok, err)
	}
	_, err := st.SuspendOwner(ctx, "o", "why", now)
	must(t, err)
	var se *store.SuspendedError
	if _, err := st.EnqueueSandbox(ctx, waiting("w2", "o", "", now), full); !errors.As(err, &se) {
		t.Fatal(err)
	}
	if _, err := st.ClaimQueued(ctx, "w1", "c", now, now.Add(time.Minute)); !errors.As(err, &se) {
		t.Fatal(err)
	}
	_, err = st.ResumeOwner(ctx, "o", now.Add(10*time.Minute))
	must(t, err)
	if w, err := st.GetQueued(ctx, "w1"); err != nil || !w.ExpiresAt.Equal(now.Add(70*time.Minute)) {
		t.Fatalf("%v %v", w.ExpiresAt, err)
	}

	_, err = st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxVCPUsPerSandbox: limit(1), MaxSandboxes: limit(1)}})
	must(t, err)
	big := waiting("big", "o", "", now)
	big.Sandbox.VCPUs = 2
	var le *store.LimitError
	if _, err := st.EnqueueSandbox(ctx, big, store.Quota{}); !errors.As(err, &le) || le.Name != store.LimitVCPUs {
		t.Fatal(err)
	}
	for i := range store.MaxQueued - 1 {
		if ok, err := st.EnqueueSandbox(ctx, waiting(fmt.Sprint("m", i), "o", "", now), store.Quota{}); err != nil || !ok {
			t.Fatal(i, ok, err)
		}
	}
	if _, err := st.EnqueueSandbox(ctx, waiting("over", "o", "", now), store.Quota{}); !errors.As(err, &le) || le.Name != store.LimitQueued || le.Used != store.MaxQueued {
		t.Fatal(err)
	}
	if ok, err := st.EnqueueSandbox(ctx, waiting("other", "p", "", now), store.Quota{}); err != nil || ok {
		t.Fatal("somebody else's queue: ", ok, err)
	}
}

// Many come and start at once: nobody is lost or twice there, the limit holds,
// and they get their places in order.
func testQueueConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	q := store.Quota{Owner: 3}
	for i := range 3 {
		must(t, st.CreateSandbox(ctx, ownedSandbox(fmt.Sprint("s", i), "o")))
	}
	const n = 12
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := st.EnqueueSandbox(ctx, waiting(fmt.Sprint("w", i), "o", "", time.Now().Add(time.Hour)), q); err != nil || !ok {
				t.Errorf("w%d: %v %v", i, ok, err)
			}
		}()
	}
	wg.Wait()
	order, err := st.ListQueued(ctx, "o")
	must(t, err)
	for i, w := range order {
		if w.Seq != int64(i+1) {
			t.Fatalf("place %d has the number %d", i, w.Seq)
		}
	}
	var mu sync.Mutex
	var placed []string
	for g := range 4 { // gateways, and clients that delete and create
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 400 {
				mu.Lock()
				done := len(placed) == n
				mu.Unlock()
				if done {
					return
				}
				step(t, st, q, g, &mu, &placed)
			}
		}()
	}
	wg.Wait()
	var want []string
	for _, w := range order {
		want = append(want, w.Sandbox.ID)
	}
	if !slices.Equal(placed, want) {
		t.Fatalf("placed %v, want %v", placed, want)
	}
}

func step(t *testing.T, st store.Store, q store.Quota, g int, mu *sync.Mutex, placed *[]string) {
	ctx := t.Context()
	live, err := st.LiveSandboxes(ctx, "o")
	if err != nil || live[""] > 3 {
		t.Errorf("%v live, %v", live, err)
	}
	l, err := st.ListQueued(ctx, "o")
	if err != nil {
		t.Error(err)
		return
	}
	i := slices.IndexFunc(l, func(w store.QueuedSandbox) bool { return !w.Placed })
	if i < 0 {
		return
	}
	id, claim, now := l[i].Sandbox.ID, fmt.Sprint("c", g, time.Now().UnixNano()), time.Now()
	if _, err := st.ClaimQueued(ctx, id, claim, now, now.Add(time.Minute)); err != nil {
		return
	}
	sb := ownedSandbox(id, "o")
	sb.State = "creating"
	mu.Lock() // the order is that of the places
	err = st.PlaceQueued(ctx, claim, sb, q)
	if err == nil {
		*placed = append(*placed, id)
	}
	mu.Unlock()
	if errors.Is(err, store.ErrQuotaExceeded) {
		if err := st.RequeueSandbox(ctx, id, claim, nil, false); err != nil {
			t.Error(err)
		}
		all, _ := st.ListSandboxes(ctx, "o")
		for _, old := range all {
			if old.State == "running" {
				if err := st.DeleteSandbox(ctx, old.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
					t.Error(err)
				}
				return
			}
		}
		return
	}
	if err != nil {
		t.Errorf("place %s: %v", id, err)
		return
	}
	sb.State = "running"
	if err := st.StartedQueued(ctx, claim, sb); err != nil {
		t.Errorf("start %s: %v", id, err)
	}
}

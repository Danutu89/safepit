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

func event(id, sandbox, state string) store.Event {
	return store.Event{ID: id, Type: "sandbox." + state, OwnerID: "o1", SandboxID: sandbox, State: state, At: us(time.Now()), Data: `{"n":1}`}
}

// eventsReady is a store that records events, with the live sandboxes s1 and s2
// of o1 on n1.
func eventsReady(t *testing.T, st store.Store) {
	t.Helper()
	ownersReady(t, st)
	must(t, st.CreateAdminToken(t.Context(), store.AdminToken{ID: "adm1", Hash: "ah", CreatedAt: us(time.Now())}))
	for _, id := range []string{"s1", "s2"} {
		must(t, st.CreateSandbox(t.Context(), ownedSandbox(id, "o1")))
	}
}

func pageIDs(p store.EventPage) string {
	ids := []string{}
	for _, ev := range p.Events {
		ids = append(ids, ev.ID)
	}
	return strings.Join(ids, " ")
}

func testEvents(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	read := func(q store.EventQuery, want string) store.EventPage {
		t.Helper()
		if q.Limit == 0 {
			q.Limit = 100
		}
		p, err := st.ListEvents(ctx, q)
		must(t, err)
		if got := pageIDs(p); got != want {
			t.Fatalf("%+v: events %q, want %q", q, got, want)
		}
		return p
	}

	// Without an admin token there is nobody to read them.
	sb := ownedSandbox("s1", "o1")
	sb.State = "creating"
	must(t, st.CreateSandbox(ctx, sb))
	sb.State = "running"
	must(t, st.UpdateSandbox(ctx, sb, event("e0", "s1", "running")))
	if on, err := st.EventsOn(ctx); err != nil || on {
		t.Fatalf("on: %v %v", on, err)
	}
	if p := read(store.EventQuery{After: -1}, ""); p.Cursor != 0 || p.More {
		t.Fatalf("%+v", p)
	}
	at := us(time.Now())
	must(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm1", Hash: "ah", CreatedAt: at}))
	must(t, st.RevokeAdminToken(ctx, "adm1", at)) // who follows them may be about to get a new one
	if on, err := st.EventsOn(ctx); err != nil || !on {
		t.Fatalf("on: %v %v", on, err)
	}

	// With each change its events, and without the change none.
	must(t, st.UpdateSandbox(ctx, sb, event("e1", "s1", "running"), event("e2", "s1", "paused")))
	got, err := st.GetSandbox(ctx, "s1")
	must(t, err)
	if got.ToldState != "paused" || got.ToldAt == 0 {
		t.Fatalf("told %q at %d", got.ToldState, got.ToldAt)
	}
	must(t, st.UpdateSandbox(ctx, sb)) // read before
	if again, _ := st.GetSandbox(ctx, "s1"); again.ToldAt != got.ToldAt || again.ToldState != "paused" {
		t.Fatalf("an update without events changed what was told: %+v", again)
	}
	missing := ownedSandbox("none", "o1")
	wantNotFound(t, st.UpdateSandbox(ctx, missing, event("x1", "none", "running")))
	wantNotFound(t, st.DeleteSandbox(ctx, "none", event("x2", "none", "destroyed")))
	if ok, err := st.MarkSandboxLost(ctx, "none", "", event("x3", "none", "lost")); ok || err != nil {
		t.Fatal(ok, err)
	}
	wantNotFound(t, st.DeleteSnapshot(ctx, "none", event("x4", "", "")))

	ar := store.AccessRequest{ID: "ar1", OwnerID: "o1", SandboxID: "s1", Hosts: []string{"a.test"}, CreatedAt: at}
	asked := store.Event{ID: "e3", Type: "access_request.created", OwnerID: "o1", At: at, Data: "{}"}
	_, made, err := st.CreateAccessRequest(ctx, ar, 5, asked)
	must(t, err)
	ar.ID, asked.ID = "ar2", "x5"
	if _, again, err := st.CreateAccessRequest(ctx, ar, 5, asked); !made || again || err != nil {
		t.Fatal(made, again, err)
	}
	must(t, st.DecideAccessRequest(ctx, "ar1", "denied", at, store.Event{ID: "e4", Type: "access_request.decided", OwnerID: "o1", At: at, Data: "{}"}))
	wantConflict(t, st.DecideAccessRequest(ctx, "ar1", "denied", at, store.Event{ID: "x6", OwnerID: "o1", At: at, Data: "{}"}))

	// The event of a snapshot says what was written, not what was asked for.
	_, err = st.SetOwner(ctx, "o2", store.OwnerChange{Limits: &store.OwnerLimits{MaxStorageMiB: limit(1)}})
	must(t, err)
	for i, owner := range []string{"o1", "o2"} {
		sn := store.Snapshot{ID: "sn" + owner, OwnerID: owner, Name: "a", NodeID: "n1", Runtime: "local", TemplateID: "t1", State: "creating"}
		made := func(id string) store.Event {
			return store.Event{ID: id, Type: "snapshot.creating", OwnerID: owner, At: at, Data: "{}"}
		}
		must(t, st.CreateSnapshot(ctx, sn, 0, made("c"+owner)))
		wantConflict(t, st.CreateSnapshot(ctx, sn, 0, made("x7")))
		sn.State, sn.SizeBytes = "ready", 10<<20
		err := st.FinishSnapshot(ctx, sn, func(w store.Snapshot) store.Event {
			return store.Event{ID: fmt.Sprintf("e%d", 5+i), Type: "snapshot." + w.State, OwnerID: owner, At: at, Data: "{}"}
		})
		if over := errors.As(err, new(*store.LimitError)); over != (owner == "o2") {
			t.Fatalf("%s: %v", owner, err)
		}
	}
	must(t, st.DeleteSandbox(ctx, "s1", event("e7", "s1", "destroyed")))
	must(t, st.DeleteSnapshot(ctx, "sno1", store.Event{ID: "e8", Type: "snapshot.error", OwnerID: "o1", At: at, Data: "{}"}))

	all := read(store.EventQuery{After: -1}, "e1 e2 e3 e4 co1 e5 co2 e6 e7 e8")
	if all.More || all.Events[7].Type != "snapshot.error" || all.Events[9].Cursor != all.Cursor {
		t.Fatalf("%+v", all)
	}
	first := all.Events[0]
	if want := event("e1", "s1", "running"); first.Type != want.Type || first.OwnerID != "o1" || first.SandboxID != "s1" || first.State != "running" || first.Data != want.Data || first.At.IsZero() {
		t.Fatalf("%+v", first)
	}

	// Pages, and filters, whose cursors mean the same.
	p := read(store.EventQuery{After: -1, Limit: 3}, "e1 e2 e3")
	if !p.More || p.Cursor != p.Events[2].Cursor {
		t.Fatalf("%+v", p)
	}
	read(store.EventQuery{After: p.Cursor, Limit: 7}, "e4 co1 e5 co2 e6 e7 e8")
	p = read(store.EventQuery{After: -1, OwnerID: "o2"}, "co2 e6")
	if p.Cursor != all.Cursor || p.More {
		t.Fatalf("%+v: the rest is not for this filter", p)
	}
	p = read(store.EventQuery{After: -1, Types: []string{"sandbox.paused", "sandbox.destroyed"}, Limit: 1}, "e2")
	read(store.EventQuery{After: p.Cursor, Types: []string{"sandbox.paused", "sandbox.destroyed"}, OwnerID: "o1", Limit: 1}, "e7")
	if last, err := st.LastEvent(ctx); err != nil || last != all.Cursor {
		t.Fatalf("%d %v", last, err)
	}
	read(store.EventQuery{After: all.Cursor}, "")
	if _, err := st.ListEvents(ctx, store.EventQuery{After: all.Cursor + 1, Limit: 1}); !errors.Is(err, store.ErrCursorExpired) {
		t.Fatalf("a cursor of another store: %v", err)
	}
}

func testNodeEvents(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	eventsReady(t, st)
	creating := ownedSandbox("s3", "o1")
	creating.State = "creating"
	must(t, st.CreateSandbox(ctx, creating))
	add := func(node, want string, evs ...store.Event) {
		t.Helper()
		must(t, st.AddNodeEvents(ctx, node, evs))
		p, err := st.ListEvents(ctx, store.EventQuery{After: -1, Limit: 100})
		must(t, err)
		if got := pageIDs(p); got != want {
			t.Fatalf("events %q, want %q", got, want)
		}
	}
	e1, e2 := event("e1", "s1", "paused"), event("e2", "s1", "running")
	add("n1", "e1 e2", e1, e2, event("x1", "none", "paused"), event("x2", "s3", "paused"))
	add("n1", "e1 e2 e3", e1, e2, event("e3", "s2", "paused")) // the answer got lost
	add("n1", "e1 e2 e3", e1)
	add("n1", "e1 e2 e3") // nothing
	if sb, _ := st.GetSandbox(ctx, "s1"); sb.ToldState != "running" {
		t.Fatalf("an event that came again counts again: told %q", sb.ToldState)
	}
	add("n2", "e1 e2 e3", event("x3", "s1", "paused")) // of another node

	// One that the node could not tell, unless it did meanwhile.
	sb, err := st.GetSandbox(ctx, "s1")
	must(t, err)
	missed := func(want bool, sb store.Sandbox, ev store.Event) {
		t.Helper()
		if added, err := st.AddMissedEvent(ctx, sb, ev); err != nil || added != want {
			t.Fatalf("added %v %v, want %v", added, err, want)
		}
	}
	missed(true, sb, event("m1", "s1", "hibernated"))
	missed(false, sb, event("x4", "s1", "hibernated"))
	if sb, _ = st.GetSandbox(ctx, "s1"); sb.ToldState != "hibernated" {
		t.Fatalf("told %q", sb.ToldState)
	}
	must(t, st.DeleteSandbox(ctx, "s1", event("e4", "s1", "destroyed")))
	missed(false, sb, event("x5", "s1", "running"))
	if ok, err := st.MarkSandboxLost(ctx, "s2", "", event("e5", "s2", "lost")); !ok || err != nil {
		t.Fatal(ok, err)
	}
	add("n1", "e1 e2 e3 m1 e4 e5", event("x6", "s1", "running"), event("x7", "s2", "running")) // nothing comes after the end

	// Many at once, some of them twice: each sandbox has the state of its last one.
	var many []store.Event
	want := "e1 e2 e3 m1 e4 e5"
	for i := range 120 {
		id := fmt.Sprintf("many%03d", i)
		must(t, st.CreateSandbox(ctx, ownedSandbox(id, "o1")))
		many = append(many, event("a"+id, id, "paused"), event("a"+id, id, "hibernated"), event("b"+id, id, "running"))
		want += " a" + id + " b" + id
	}
	must(t, st.AddNodeEvents(ctx, "n1", many))
	must(t, st.AddNodeEvents(ctx, "n1", many))
	p, err := st.ListEvents(ctx, store.EventQuery{After: -1, Limit: 1000})
	must(t, err)
	if got := pageIDs(p); got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
	for i, ev := range p.Events[6:] {
		if ev.Cursor != p.Events[5].Cursor+int64(i)+1 {
			t.Fatalf("%s has the cursor %d", ev.ID, ev.Cursor)
		}
		if sb, err := st.GetSandbox(ctx, ev.SandboxID); err != nil || sb.ToldState != "running" || sb.ToldAt != p.Events[6+i|1].Cursor {
			t.Fatalf("%s: told %q at %d, %v", sb.ID, sb.ToldState, sb.ToldAt, err)
		}
	}
}

func testEventsPruned(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	eventsReady(t, st)
	now := us(time.Now())
	const n = 1203 // more than one step
	for from := 0; from < n; from += 200 {
		var evs []store.Event
		for i := from; i < min(n, from+200); i++ {
			ev := event(fmt.Sprintf("e%04d", i), "s1", "paused")
			ev.At = now.Add(time.Duration(i-n) * time.Minute)
			evs = append(evs, ev)
		}
		must(t, st.AddNodeEvents(ctx, "n1", evs))
	}
	all, err := st.ListEvents(ctx, store.EventQuery{After: -1, Limit: 2 * n})
	must(t, err)
	if len(all.Events) != n {
		t.Fatalf("%d events", len(all.Events))
	}
	prune := func(before time.Time, want int64) {
		t.Helper()
		if gone, err := st.PruneEvents(ctx, before); err != nil || gone != want {
			t.Fatalf("%d events deleted, want %d: %v", gone, want, err)
		}
	}
	prune(all.Events[0].At, 0)
	prune(all.Events[1100].At, 1100)
	prune(all.Events[1100].At, 0)
	kept, err := st.ListEvents(ctx, store.EventQuery{After: -1, Limit: 1})
	must(t, err)
	if pageIDs(kept) != "e1100" {
		t.Fatalf("the oldest is %s", pageIDs(kept))
	}
	// The cursor of the last one deleted misses nothing; the one before does.
	if p, err := st.ListEvents(ctx, store.EventQuery{After: all.Events[1099].Cursor, Limit: 1}); err != nil || pageIDs(p) != "e1100" {
		t.Fatalf("%s %v", pageIDs(p), err)
	}
	for _, q := range []store.EventQuery{{After: all.Events[1098].Cursor}, {After: 0}, {After: 0, OwnerID: "nobody"}} {
		q.Limit = 1
		if _, err := st.ListEvents(ctx, q); !errors.Is(err, store.ErrCursorExpired) {
			t.Fatalf("%+v: %v", q, err)
		}
	}
	// With all of them gone the cursors go on.
	prune(now.Add(time.Hour), n-1100)
	if p, err := st.ListEvents(ctx, store.EventQuery{After: all.Cursor, Limit: 1}); err != nil || p.Cursor != all.Cursor || len(p.Events) > 0 {
		t.Fatalf("%+v %v", p, err)
	}
	must(t, st.AddNodeEvents(ctx, "n1", []store.Event{event("new", "s2", "paused")}))
	if p, err := st.ListEvents(ctx, store.EventQuery{After: all.Cursor, Limit: 1}); err != nil || pageIDs(p) != "new" || p.Cursor <= all.Cursor {
		t.Fatalf("%+v %v", p, err)
	}
}

// testEventsConcurrent has readers follow the stream while many write: each one
// must see every event once, and those of a sandbox in their order.
func testEventsConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	eventsReady(t, st)
	const boxes, each, readers = 8, 25, 3
	for b := range boxes {
		must(t, st.CreateSandbox(ctx, ownedSandbox(fmt.Sprintf("c%d", b), "o1")))
	}
	var writers, wg sync.WaitGroup
	for b := range boxes {
		writers.Add(1)
		go func() {
			defer writers.Done()
			id := fmt.Sprintf("c%d", b)
			for i := range each {
				ev := event(fmt.Sprintf("%s-%02d", id, i), id, "paused")
				var err error
				if b%2 == 0 {
					err = st.AddNodeEvents(ctx, "n1", []store.Event{ev})
				} else {
					err = st.UpdateSandbox(ctx, ownedSandbox(id, "o1"), ev)
				}
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	written := make(chan struct{})
	go func() { writers.Wait(); close(written) }()
	for r := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var got []string
			for after := int64(0); ; {
				over := false
				select {
				case <-written:
					over = true
				default:
				}
				p, err := st.ListEvents(ctx, store.EventQuery{After: after, Limit: 7 + r})
				if err != nil {
					t.Error(err)
					return
				}
				for _, ev := range p.Events {
					got = append(got, ev.ID)
				}
				after = p.Cursor
				if over && !p.More {
					break
				}
			}
			next := map[string]int{}
			for _, id := range got {
				box, _, _ := strings.Cut(id, "-")
				if want := fmt.Sprintf("%s-%02d", box, next[box]); id != want {
					t.Errorf("reader %d: %s came where %s should: %v", r, id, want, got)
					return
				}
				next[box]++
			}
			if len(got) != boxes*each {
				slices.Sort(got)
				t.Errorf("reader %d: %d events, want %d", r, len(got), boxes*each)
			}
		}()
	}
	wg.Wait()
}

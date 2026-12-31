package storetest

import (
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func testMoves(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	for _, n := range []string{"a", "b", "c"} {
		must(t, st.UpsertNode(ctx, store.Node{ID: n, Runtime: "local", State: "ready", CreatedAt: now}))
	}
	sb := ownedSandbox("s1", "o1")
	sb.NodeID = "a"
	must(t, st.CreateSandbox(ctx, sb))
	is := func(node, state, move, to string, moves int) {
		t.Helper()
		got, err := st.GetSandbox(ctx, "s1")
		must(t, err)
		if got.NodeID != node || got.State != state || got.MoveID != move || got.MoveTo != to || got.Moves != moves {
			t.Fatalf("%s %s, move %q to %q, %d moves; want %s %s, %q to %q, %d",
				got.NodeID, got.State, got.MoveID, got.MoveTo, got.Moves, node, state, move, to, moves)
		}
	}
	counts := func(want map[string]int) {
		t.Helper()
		load, err := st.LoadByNode(ctx)
		must(t, err)
		got := map[string]int{}
		for id, l := range load {
			got[id] = l.Sandboxes
			cur, err := st.GetSandbox(ctx, "s1")
			must(t, err)
			takes := proto.RoomOf(cur.VCPUs, cur.MemoryMiB)
			if cur.State == "hibernated" {
				takes = proto.Room{}
			}
			if l.Sandboxes != 1 || l.Taken != takes {
				t.Fatalf("on %s: %+v, want one that takes %+v", id, l, takes)
			}
		}
		if !maps.Equal(got, want) {
			t.Fatalf("counts %v, want %v", got, want)
		}
	}
	moving := func(want ...string) {
		t.Helper()
		all, err := st.ListMoving(ctx)
		must(t, err)
		var ids []string
		for _, s := range all {
			ids = append(ids, s.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("moving: %v, want %v", ids, want)
		}
	}
	moving()
	wantNotFound(t, st.BeginMove(ctx, "s1", "m1", "b", "c")) // it is not there
	wantNotFound(t, st.BeginMove(ctx, "none", "m1", "a", "b"))
	must(t, st.BeginMove(ctx, "s1", "m1", "a", "b"))
	is("a", "running", "m1", "b", 0)
	moving("s1")
	counts(map[string]int{"a": 1, "b": 1})
	wantNotFound(t, st.BeginMove(ctx, "s1", "m2", "a", "c"))
	wantNotFound(t, st.FinishMove(ctx, "s1", "m2"))
	wantNotFound(t, st.CancelMove(ctx, "s1", "m2"))

	before, err := st.GetSandbox(ctx, "s1")
	must(t, err)
	before.State = "hibernated"
	must(t, st.UpdateSandbox(ctx, before)) // what changes meanwhile leaves the mark
	is("a", "hibernated", "m1", "b", 0)
	must(t, st.CancelMove(ctx, "s1", "m1"))
	is("a", "hibernated", "", "", 0)
	moving()
	wantNotFound(t, st.FinishMove(ctx, "s1", "m1"))
	wantNotFound(t, st.FinishMove(ctx, "s1", ""))
	wantNotFound(t, st.CancelMove(ctx, "s1", ""))

	must(t, st.BeginMove(ctx, "s1", "m3", "a", "b"))
	must(t, st.MarkSuspended(ctx, "s1", "a", "", store.SuspendedPaused))
	must(t, st.FinishMove(ctx, "s1", "m3", store.Event{ID: "e1", Type: "sandbox.moved", OwnerID: "o1", SandboxID: "s1", At: now, Data: "{}"}))
	is("b", "hibernated", "", "", 1)
	counts(map[string]int{"b": 1})
	if got, _ := st.GetSandbox(ctx, "s1"); got.Suspended != "" {
		t.Errorf("the new node counts as told of a suspension: %q", got.Suspended)
	} else if !got.GuardDue {
		t.Error("the new node counts as told of what holds")
	}
	wantNotFound(t, st.FinishMove(ctx, "s1", "m3"))

	// Who read it before the move doesn't undo it, and keeps the rest.
	before.State, before.Metadata = "running", map[string]string{"k": "v"}
	must(t, st.UpdateSandbox(ctx, before))
	is("b", "hibernated", "", "", 1)
	if got, _ := st.GetSandbox(ctx, "s1"); got.Metadata["k"] != "v" {
		t.Errorf("metadata: %v", got.Metadata)
	}
	after, err := st.GetSandbox(ctx, "s1")
	must(t, err)
	after.State = "running"
	must(t, st.UpdateSandbox(ctx, after))
	is("b", "running", "", "", 1)

	// Of many that begin a move only one has it.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []string
	for _, id := range []string{"x1", "x2", "x3", "x4", "x5"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := st.BeginMove(ctx, "s1", id, "b", "a"); err == nil {
				mu.Lock()
				defer mu.Unlock()
				won = append(won, id)
			} else if !errors.Is(err, store.ErrNotFound) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 {
		t.Fatalf("%v have the move", won)
	}
	is("b", "running", won[0], "a", 1)

	must(t, st.DeleteSandbox(ctx, "s1"))
	wantNotFound(t, st.FinishMove(ctx, "s1", won[0]))
	moving()
	counts(map[string]int{})
	for _, state := range []string{"creating", "error", "lost"} {
		bad := ownedSandbox("s-"+state, "o1")
		bad.NodeID, bad.State = "a", state
		must(t, st.CreateSandbox(ctx, bad))
		wantNotFound(t, st.BeginMove(ctx, bad.ID, "m1", "a", "b"))
	}
}

func testMoveRequests(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	list := func(from, id string, want ...store.MoveRequest) {
		t.Helper()
		got, err := st.ListMoves(ctx, from, id)
		must(t, err)
		if got == nil || !slices.EqualFunc(got, want, func(a, b store.MoveRequest) bool {
			same := a.UpdatedAt.Sub(b.UpdatedAt).Abs() < time.Minute
			a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
			return same && a == b
		}) {
			t.Fatalf("requests of %q %q:\n%+v\nwant\n%+v", from, id, got, want)
		}
	}
	list("", "")
	a1 := store.MoveRequest{SandboxID: "s1", From: "a", Drain: true, Avoid: "provider=x,zone=y", Until: now.Add(time.Minute), State: store.MoveWaiting, CreatedAt: now, UpdatedAt: now}
	a2 := store.MoveRequest{SandboxID: "s2", From: "a", To: "b", Force: true, Check: true, Until: now.Add(time.Hour), State: store.MoveWaiting, Note: "n", CreatedAt: now, UpdatedAt: now}
	b := store.MoveRequest{SandboxID: "s3", From: "b", Until: now, State: store.MoveWaiting, CreatedAt: now.Add(-time.Minute), UpdatedAt: now}
	must(t, st.RequestMoves(ctx, nil))
	must(t, st.RequestMoves(ctx, []store.MoveRequest{a2, a1, b}))
	list("", "", b, a1, a2)
	list("a", "", a1, a2)
	list("", "s2", a2)
	list("b", "s2")

	done := a1
	done.To, done.State, done.Note = "b", store.MoveDone, "went"
	must(t, st.AnswerMove(ctx, done))
	list("", "s1", done)
	again := a1
	again.CreatedAt, again.UpdatedAt = now.Add(time.Second), now
	must(t, st.RequestMoves(ctx, []store.MoveRequest{again}))
	wantNotFound(t, st.AnswerMove(ctx, done)) // of the one before
	list("", "s1", again)

	failed := a2
	failed.State, failed.Note = store.MoveFailed, "no"
	must(t, st.AnswerMove(ctx, failed))
	must(t, st.PruneMoves(ctx, now.Add(-time.Hour)))
	list("a", "", failed, again)
	must(t, st.PruneMoves(ctx, time.Now().Add(time.Minute)))
	list("", "", b, again)
}

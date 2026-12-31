package storetest

import (
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testSleeps(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	for _, n := range []string{"a", "b"} {
		must(t, st.UpsertNode(ctx, store.Node{ID: n, Runtime: "local", State: "ready", CreatedAt: now}))
	}
	sb := ownedSandbox("s1", "o1")
	sb.NodeID = "a"
	must(t, st.CreateSandbox(ctx, sb))
	const big = int64(1) << 51 // microseconds since 1970 need as many bits
	set := func(node, sleep string, n int64, want store.SleepIs, at int64) {
		t.Helper()
		is, got, err := st.SetSleep(ctx, node, "s1", sleep, n)
		if err != nil || is != want || got != at {
			t.Fatalf("%s says %q %d: %d, number %d (%v); want %d, %d", node, sleep, n, is, got, err, want, at)
		}
	}
	has := func(sleep string, n int64) store.Sandbox {
		t.Helper()
		got, err := st.GetSandbox(ctx, "s1")
		must(t, err)
		if got.Sleep != sleep || got.SleepN != n {
			t.Fatalf("the row has %q %d, want %q %d", got.Sleep, got.SleepN, sleep, n)
		}
		return got
	}
	before := has("", 0)
	set("a", "r1", big, store.SleepSet, big)
	set("a", "r1", big, store.SleepSet, big) // the answer was lost, and it says so again
	if got := has("r1", big); !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Error("a report changed updated_at")
	}
	set("a", "", big, store.SleepBehind, big)
	set("a", "", big+2, store.SleepSet, big+2)
	set("a", "r1", big+1, store.SleepBehind, big+2) // it comes late
	has("", big+2)
	set("a", "r2", big+3, store.SleepSet, big+3)
	set("b", "", big+9, store.SleepForeign, big+3)
	if is, _, err := st.SetSleep(ctx, "a", "none", "r", 1); err != nil || is != store.SleepGone {
		t.Fatalf("of no sandbox: %d %v", is, err)
	}

	// What else changes the row leaves it alone.
	cur := has("r2", big+3)
	cur.State, cur.Sleep, cur.SleepN = "hibernated", "", 0
	must(t, st.UpdateSandbox(ctx, cur))
	has("r2", big+3)

	wantNotFound(t, st.BeginTakeover(ctx, "s1", "m1", "a", "b", "r1", big+3))
	wantNotFound(t, st.BeginTakeover(ctx, "s1", "m1", "a", "b", "r2", big+2))
	wantNotFound(t, st.BeginTakeover(ctx, "s1", "m1", "b", "a", "r2", big+3))
	must(t, st.BeginTakeover(ctx, "s1", "m1", "a", "b", "r2", big+3))
	set("a", "", big+4, store.SleepMoving, big+3) // it can't wake any more
	wantNotFound(t, st.BeginTakeover(ctx, "s1", "m2", "a", "b", "r2", big+3))
	must(t, st.CancelMove(ctx, "s1", "m1"))
	set("a", "", big+4, store.SleepSet, big+4)
	wantNotFound(t, st.BeginTakeover(ctx, "s1", "m3", "a", "b", "r2", big+3)) // it woke
	set("a", "r3", big+5, store.SleepSet, big+5)
	must(t, st.BeginTakeover(ctx, "s1", "m3", "a", "b", "r3", big+5))
	must(t, st.FinishMove(ctx, "s1", "m3"))
	has("r3", big+5)
	set("a", "", big+6, store.SleepForeign, big+5)
	set("b", "", big+6, store.SleepSet, big+6)
	must(t, st.DeleteSandbox(ctx, "s1"))
	set("b", "r4", big+7, store.SleepGone, 0)

	r := store.MoveRequest{SandboxID: "s1", From: "a", Lost: true, Unreported: true, Until: now, State: store.MoveLost, CreatedAt: now, UpdatedAt: now}
	must(t, st.RequestMoves(ctx, []store.MoveRequest{r}))
	if rs, err := st.ListMoves(ctx, "a", ""); err != nil || len(rs) != 1 || rs[0] != r {
		t.Fatalf("a request about a lost node: %+v %v", rs, err)
	}
}

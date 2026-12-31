package storetest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testLeftovers(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	for _, id := range []string{"n1", "n2"} {
		must(t, st.UpsertNode(ctx, store.Node{ID: id, Runtime: "local", State: "ready", CreatedAt: now}))
	}
	ids := []string{"nobody's"}
	for _, id := range []string{"lives", "sleeps", "lost", "moves", "gone", "gone-lost"} {
		sb := ownedSandbox(id, "o1")
		sb.NodeID, sb.State = "n1", "running"
		if id == "sleeps" || id == "moves" {
			sb.State = "hibernated"
		}
		must(t, st.CreateSandbox(ctx, sb))
		ids = append(ids, id)
	}
	for _, id := range []string{"lost", "gone-lost"} {
		if _, err := st.MarkSandboxLost(ctx, id, "gone"); err != nil {
			t.Fatal(err)
		}
	}
	must(t, st.BeginMove(ctx, "moves", "m1", "n1", "n2"))
	must(t, st.DeleteSandbox(ctx, "gone"))
	must(t, st.DeleteSandbox(ctx, "gone-lost"))
	is := func(ids []string, before time.Time, want ...string) {
		t.Helper()
		got, err := st.DeletedSandboxes(ctx, ids, before)
		if slices.Sort(got); err != nil || !slices.Equal(got, want) {
			t.Fatalf("deleted before %v: %v, %v, want %v", before, got, err, want)
		}
	}
	later := time.Now().Add(time.Hour)
	is(ids, later, "gone", "gone-lost")
	is(ids, now.Add(-time.Hour))
	is(nil, later)
	is([]string{"lives", "gone"}, later, "gone")
	// More than the database takes at once.
	for i := range 3000 {
		ids = append(ids, fmt.Sprint("other", i))
	}
	is(ids, later, "gone", "gone-lost")
}

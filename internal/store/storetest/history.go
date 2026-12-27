package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testPruneHistory(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	h := st.(store.HistoryStore)
	now := us(time.Now())
	cut := now.Add(-24 * time.Hour)
	old, recent := cut.Add(-time.Hour), cut.Add(time.Hour)
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k", CreatedAt: old}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready", CreatedAt: old}))
	sandbox := func(id, parent string, deleted *time.Time) {
		t.Helper()
		sb := store.Sandbox{ID: id, OwnerID: "o", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running",
			ParentID: parent, CreatedAt: old, DeletedAt: deleted}
		if deleted != nil {
			sb.State = "destroyed"
		}
		must(t, st.CreateSandbox(ctx, sb))
	}
	sandbox("live", "", nil)
	sandbox("parent", "", &old) // of a live fork: its row has to stay
	sandbox("fork", "parent", nil)
	sandbox("recent", "", &recent)
	// More rows than one step takes.
	const many = 620
	for i := range many {
		sandbox(fmt.Sprintf("gone-%04d", i), "", &old)
		must(t, st.AppendUsage(ctx, store.UsageEvent{SandboxID: "gone", OwnerID: "o", Kind: "exec", At: old}))
	}
	must(t, st.AppendUsage(ctx, store.UsageEvent{SandboxID: "live", OwnerID: "o", Kind: "exec", At: recent}))
	// Written late by a replica with a slow clock.
	must(t, st.AppendUsage(ctx, store.UsageEvent{SandboxID: "live", OwnerID: "o", Kind: "exec", At: old}))

	got, err := h.PruneHistory(ctx, cut)
	must(t, err)
	if want := (store.Pruned{Usage: many + 1, Sandboxes: many}); got != want {
		t.Fatalf("pruned %+v, want %+v", got, want)
	}
	left, err := st.ListUsage(ctx, "")
	must(t, err)
	if len(left) != 1 || !left[0].At.Equal(recent) {
		t.Fatalf("usage left: %+v", left)
	}
	for _, id := range []string{"live", "fork"} {
		if _, err := st.GetSandbox(ctx, id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	got, err = h.PruneHistory(ctx, cut)
	must(t, err)
	if got != (store.Pruned{}) {
		t.Fatalf("the second time: %+v", got)
	}

	// Without its fork the row of the parent goes too.
	must(t, st.DeleteSandbox(ctx, "fork"))
	got, err = h.PruneHistory(ctx, time.Now().Add(time.Hour))
	must(t, err)
	if got.Usage != 1 || got.Sandboxes < 2 {
		t.Fatalf("at the end: %+v, want the fork and the recent one gone", got)
	}
	got, err = h.PruneHistory(ctx, time.Now().Add(time.Hour))
	must(t, err)
	if got.Sandboxes > 1 {
		t.Fatalf("at the very end: %+v", got)
	}
	if _, err := st.GetSandbox(ctx, "live"); err != nil {
		t.Fatal(err)
	}
}

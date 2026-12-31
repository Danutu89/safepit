package storetest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testSnapshotKeys(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ks := st.(store.SnapshotKeyStore)
	ownersReady(t, st)
	must(t, st.UpsertNode(ctx, store.Node{ID: "a", Runtime: "local", State: "ready", CreatedAt: now}))
	for _, id := range []string{"s1", "s2"} {
		sb := ownedSandbox(id, "o1")
		sb.NodeID = "a"
		must(t, st.CreateSandbox(ctx, sb))
	}
	must(t, st.CreateSnapshot(ctx, store.Snapshot{ID: "x1", OwnerID: "o1", Name: "x1", NodeID: "a", Runtime: "local", TemplateID: ownedSandbox("s", "o1").TemplateID, State: "creating", CreatedAt: now}, 10))
	is := func(kind, id, want string) {
		t.Helper()
		got, err := ks.GetSnapshotKey(ctx, kind, id)
		if want == "" && errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil || got != want {
			t.Fatalf("the key of %s %s is %q (%v), want %q", kind, id, got, err, want)
		}
	}
	is(store.KeyOfSandbox, "s1", "")
	for _, k := range [][3]string{{store.KeyOfSandbox, "s1", "k1"}, {store.KeyOfSandbox, "s2", "k2"}, {store.KeyOfSnapshot, "x1", "k3"},
		{store.KeyOfSnapshot, "s1", "gone"}, {store.KeyOfSandbox, "x1", "gone"}} {
		if got, err := ks.AddSnapshotKey(ctx, k[0], k[1], k[2]); err != nil || got != k[2] {
			t.Fatalf("add %v: %q %v", k, got, err)
		}
	}
	// A second key does not take the place of the first.
	if got, err := ks.AddSnapshotKey(ctx, store.KeyOfSandbox, "s1", "other"); err != nil || got != "k1" {
		t.Fatalf("a second key: %q %v", got, err)
	}
	must(t, ks.PruneSnapshotKeys(ctx, now.Add(-time.Hour)))
	is(store.KeyOfSandbox, "x1", "gone") // too new
	must(t, ks.PruneSnapshotKeys(ctx, now.Add(time.Hour)))
	is(store.KeyOfSandbox, "x1", "")
	is(store.KeyOfSnapshot, "s1", "")
	is(store.KeyOfSandbox, "s1", "k1")
	is(store.KeyOfSnapshot, "x1", "k3")
	if _, err := st.MarkSandboxLost(ctx, "s2", "gone"); err != nil {
		t.Fatal(err)
	}
	must(t, st.DeleteSandbox(ctx, "s1"))
	must(t, ks.PruneSnapshotKeys(ctx, now.Add(time.Hour)))
	is(store.KeyOfSandbox, "s1", "")
	is(store.KeyOfSandbox, "s2", "k2") // lost is not deleted
	must(t, st.DeleteSnapshot(ctx, "x1"))
	must(t, ks.PruneSnapshotKeys(ctx, now.Add(time.Hour)))
	is(store.KeyOfSnapshot, "x1", "")

	// Replicas that make a key at the same time end with the same one.
	var wg sync.WaitGroup
	got := make([]string, 8)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if got[i], err = ks.AddSnapshotKey(ctx, store.KeyOfSandbox, "s3", fmt.Sprint("k", i)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, k := range got {
		if k != got[0] || k == "" {
			t.Fatalf("different keys: %v", got)
		}
	}
}

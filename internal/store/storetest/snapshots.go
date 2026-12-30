package storetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testSnapshots(t *testing.T, st store.Store) {
	defer st.Close()
	must(t, st.UpsertTemplate(t.Context(), store.Template{ID: "base", Name: "base"}))
	ctx := context.Background()
	at := us(time.Now().Add(-time.Hour))
	snap := func(id, owner, name string, after time.Duration) store.Snapshot {
		return store.Snapshot{ID: id, OwnerID: owner, Name: name, APIKeyID: "k", NodeID: "n1", Shared: true, Runtime: "gvisor",
			CPUTemplate: "T2", TemplateID: "base", RootOnly: true, SourceID: "sb1", Image: "alpine", State: "creating", CreatedAt: at.Add(after)}
	}
	same := func(got, want store.Snapshot) {
		t.Helper()
		if time.Since(got.UpdatedAt) > time.Minute {
			t.Errorf("updated at %v", got.UpdatedAt)
		}
		got.UpdatedAt = time.Time{}
		if got != want {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	}
	a, b, other := snap("snap-a", "o1", "a", time.Second), snap("snap-b", "o1", "b", 0), snap("snap-c", "o2", "a", 0)
	for _, sn := range []store.Snapshot{a, b, other} {
		must(t, st.CreateSnapshot(ctx, sn, 2))
	}
	wantConflict(t, st.CreateSnapshot(ctx, snap("snap-d", "o1", "a", 0), 0))
	wantConflict(t, st.CreateSnapshot(ctx, snap("snap-a", "o3", "x", 0), 0))
	if err := st.CreateSnapshot(ctx, snap("snap-d", "o1", "d", 0), 2); !errors.Is(err, store.ErrTooManySnapshots) {
		t.Fatalf("a third of two: %v", err)
	}
	for ref, want := range map[string]store.Snapshot{"a": a, "snap-a": a, "b": b} {
		got, err := st.GetSnapshot(ctx, "o1", ref)
		must(t, err)
		same(got, want)
	}
	for _, ref := range []string{"", "snap-c", "c"} {
		_, err := st.GetSnapshot(ctx, "o1", ref)
		wantNotFound(t, err)
	}
	// An id wins over a name that looks like it.
	trick := snap("snap-e", "o1", "snap-a", 0)
	must(t, st.CreateSnapshot(ctx, trick, 0))
	got, err := st.GetSnapshot(ctx, "o1", "snap-a")
	must(t, err)
	same(got, a)
	must(t, st.DeleteSnapshot(ctx, "snap-e"))

	ids := func(owner string) string {
		t.Helper()
		l, err := st.ListSnapshots(ctx, owner)
		must(t, err)
		if l == nil {
			t.Fatal("a nil list")
		}
		var out []string
		for _, sn := range l {
			out = append(out, sn.ID)
		}
		return strings.Join(out, " ")
	}
	if ids("o1") != "snap-b snap-a" || ids("") != "snap-b snap-c snap-a" || ids("o9") != "" {
		t.Fatalf("lists: %q, %q, %q", ids("o1"), ids(""), ids("o9"))
	}

	done := a
	done.State, done.Config, done.SizeBytes, done.VCPUs, done.MemoryMiB, done.DiskMiB = "ready", "{}", 1<<40, 2, 512, 4096
	done.Shared, done.CPUTemplate = true, "T2S"
	try := done
	try.OwnerID, try.Name, try.NodeID = "o9", "z", "n9" // not what it may change
	must(t, st.FinishSnapshot(ctx, try))
	got, err = st.GetSnapshot(ctx, "o1", "a")
	must(t, err)
	same(got, done)
	failed := done
	failed.State, failed.Error = "error", "late"
	wantNotFound(t, st.FinishSnapshot(ctx, failed)) // it is ready
	wantNotFound(t, st.FinishSnapshot(ctx, snap("snap-x", "o1", "x", 0)))

	must(t, st.DeleteSnapshot(ctx, "snap-a"))
	wantNotFound(t, st.DeleteSnapshot(ctx, "snap-a"))
	must(t, st.CreateSnapshot(ctx, snap("snap-f", "o1", "a", 0), 2)) // the name is free
}

func testSnapshotLimitConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := st.CreateSnapshot(ctx, store.Snapshot{ID: fmt.Sprint("snap-", i), OwnerID: "o", Name: fmt.Sprint(i), NodeID: "n",
				Runtime: "local", TemplateID: "t", State: "creating"}, 3)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				made++
			case !errors.Is(err, store.ErrTooManySnapshots):
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if made != 3 {
		t.Fatalf("made %d of 3", made)
	}
}

// All the sandboxes of a call fit, or none is made.
func testSandboxBatchQuota(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "t1"}))
	qs := st.(store.SandboxQuotaStore)
	batch := func(ids ...string) (out []store.Sandbox) {
		for _, id := range ids {
			out = append(out, store.Sandbox{ID: id, OwnerID: "o", APIKeyID: "k", TemplateID: "t1", Runtime: "local", State: "creating",
				Metadata: map[string]string{"n": id}})
		}
		return out
	}
	count := func(want int) {
		t.Helper()
		l, err := st.ListSandboxes(ctx, "o")
		must(t, err)
		if len(l) != want {
			t.Fatalf("%d sandboxes, want %d", len(l), want)
		}
	}
	must(t, qs.CreateSandboxesWithQuota(ctx, nil, store.Quota{Owner: 1}))
	must(t, qs.CreateSandboxesWithQuota(ctx, batch("a", "b"), store.Quota{Owner: 4}))
	count(2)
	var qe *store.QuotaError
	if err := qs.CreateSandboxesWithQuota(ctx, batch("c", "d", "e"), store.Quota{Owner: 4}); !errors.As(err, &qe) || qe.Max != 4 || qe.Key {
		t.Fatalf("three where two fit: %v", err)
	}
	if err := qs.CreateSandboxesWithQuota(ctx, batch("c", "d"), store.Quota{Owner: 9, Key: 3}); !errors.As(err, &qe) || qe.Max != 3 || !qe.Key {
		t.Fatalf("two where the key has one left: %v", err)
	}
	wantConflict(t, qs.CreateSandboxesWithQuota(ctx, batch("c", "a"), store.Quota{Owner: 9}))
	wantConflict(t, qs.CreateSandboxesWithQuota(ctx, batch("c", "c"), store.Quota{}))
	count(2)
	must(t, qs.CreateSandboxesWithQuota(ctx, batch("c", "d"), store.Quota{Owner: 4, Key: 4}))
	count(4)
	got, err := st.GetSandbox(ctx, "d")
	must(t, err)
	if got.Metadata["n"] != "d" {
		t.Fatalf("metadata %v", got.Metadata)
	}
}

func testSandboxMetadataFilter(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "t1"}))
	odd := map[string]string{`q"uote'?`: `v\a%l"`, "fork_of": "x", "true": "true", "1": "1", "": ""}
	for i, meta := range []map[string]string{nil, {}, {"fork_of": "x"}, {"fork_of": "y"}, odd, {"fork_of": "x", "team": "b"}} {
		must(t, st.CreateSandbox(ctx, store.Sandbox{ID: fmt.Sprint("s", i), OwnerID: "o", TemplateID: "t1", Runtime: "local", State: "running",
			Metadata: meta, CreatedAt: time.Now().Add(time.Duration(i) * time.Second)}))
	}
	for want, meta := range map[string]map[string]string{
		"s0 s1 s2 s3 s4 s5": nil,
		"s2 s4 s5":          {"fork_of": "x"},
		"s5":                {"fork_of": "x", "team": "b"},
		"s4":                odd,
		"":                  {"fork_of": ""},
	} {
		// In pages of two, so that the filter and the cursor work together.
		var got []string
		q := store.SandboxPage{OwnerID: "o", Metadata: meta, Limit: 2}
		for {
			page, err := st.ListSandboxPage(ctx, q)
			must(t, err)
			for _, sb := range page {
				got = append(got, sb.ID)
				q.After = store.SandboxCursor{CreatedAt: sb.CreatedAt, ID: sb.ID}
			}
			if len(page) < 2 {
				break
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%v: got %v, want %s", meta, got, want)
		}
	}
}

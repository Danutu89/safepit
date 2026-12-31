package storetest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// testSandboxLists holds the reads that stand in for a list of everything:
// they must give what ListSandboxes would.
func testSandboxLists(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	base := us(time.Now().Add(-time.Hour))
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
	for _, id := range []string{"n1", "n2", "n3"} {
		must(t, st.UpsertNode(ctx, store.Node{ID: id, Runtime: "local", State: "ready", TokenHash: store.HashKey(id)}))
	}

	counts, err := st.LoadByNode(ctx)
	must(t, err)
	if len(counts) != 0 {
		t.Fatalf("an empty store counts %v", counts)
	}

	// Three at each moment, so that a page also ends between two of them.
	for i := range 12 {
		must(t, st.CreateSandbox(ctx, store.Sandbox{
			ID: fmt.Sprintf("s%02d", 11-i), OwnerID: "o1", TemplateID: "base", NodeID: []string{"n1", "n2"}[i%2], Runtime: "local",
			State: []string{"running", "paused", "hibernated", "creating"}[i%4], APIKeyID: []string{"k1", "k2", "k2"}[i%3],
			VCPUs: i % 3, MemoryMiB: i % 5 * 1024, // 0 is one from before sizes were kept
			Metadata: map[string]string{"i": fmt.Sprint(i)}, CreatedAt: base.Add(time.Duration(i/3) * time.Second),
		}))
	}
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: "other", OwnerID: "o2", TemplateID: "base", NodeID: "n1", State: "running", APIKeyID: "k1", CreatedAt: base}))
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: "nowhere", OwnerID: "o2", TemplateID: "base", State: "error", CreatedAt: base}))
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: "alone", OwnerID: "o2", TemplateID: "base", NodeID: "n3", State: "running", CreatedAt: base}))

	check := func() {
		t.Helper()
		all, err := st.ListSandboxes(ctx, "")
		must(t, err)
		want := map[string]store.NodeLoad{}
		for _, sb := range all {
			if sb.NodeID == "" || sb.State == "lost" {
				continue
			}
			l, room := want[sb.NodeID], proto.RoomOf(sb.VCPUs, sb.MemoryMiB)
			l.Sandboxes++
			if sb.State != "hibernated" {
				l.Taken = l.Taken.Plus(room)
			}
			if sb.State == "creating" {
				l.Starting, l.StartingRoom = l.Starting+1, l.StartingRoom.Plus(room)
			}
			want[sb.NodeID] = l
		}
		got, err := st.LoadByNode(ctx)
		must(t, err)
		if !maps.Equal(got, want) {
			t.Errorf("sandboxes by node: %v, want %v", got, want)
		}
		for _, owner := range []string{"o1", "o2", "nobody"} {
			owned, keyed := 0, map[string]int{}
			for _, sb := range all {
				if sb.OwnerID == owner && sb.State != "lost" {
					owned++
					keyed[sb.APIKeyID]++
				}
			}
			use, err := st.UseOfOwner(ctx, owner)
			must(t, err)
			if use.Sandboxes != owned {
				t.Errorf("%s has %d sandboxes, want %d", owner, use.Sandboxes, owned)
			}
			for _, key := range []string{"k1", "k2", "k3", ""} {
				n, err := st.CountKeySandboxes(ctx, owner, key)
				must(t, err)
				if n != keyed[key] {
					t.Errorf("%s has %d sandboxes of key %q, want %d", owner, n, key, keyed[key])
				}
			}
		}
		for _, node := range []string{"n1", "n2", "n3", "n4", ""} {
			var want []string
			for _, sb := range all {
				if node != "" && sb.NodeID == node {
					want = append(want, sb.ID)
				}
			}
			list, err := st.ListNodeSandboxes(ctx, node)
			must(t, err)
			got := ids(list)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("sandboxes on %q: %v, want %v", node, got, want)
			}
		}
		for _, key := range []string{"", "k1", "k2", "k3"} {
			var want []string
			for _, sb := range all {
				if sb.OwnerID == "o1" && (key == "" || sb.APIKeyID == key) {
					want = append(want, sb.ID)
				}
			}
			for _, limit := range []int{1, 2, 5, 100} {
				var got []string
				q := store.SandboxPage{OwnerID: "o1", APIKeyID: key, Limit: limit}
				for {
					page, err := st.ListSandboxPage(ctx, q)
					must(t, err)
					if len(page) == 0 {
						break
					}
					if len(page) > limit || len(got) > len(want) {
						t.Fatalf("a page of %d has %d sandboxes, after %v", limit, len(page), got)
					}
					got = append(got, ids(page)...)
					last := page[len(page)-1]
					q.After = store.SandboxCursor{CreatedAt: last.CreatedAt, ID: last.ID}
				}
				if !slices.Equal(got, want) {
					t.Errorf("pages of %d with key %q: %v, want %v", limit, key, got, want)
				}
			}
		}
	}
	check()

	// A page holds whole records.
	page, err := st.ListSandboxPage(ctx, store.SandboxPage{OwnerID: "o1", Limit: 1})
	must(t, err)
	whole, err := st.GetSandbox(ctx, page[0].ID)
	must(t, err)
	if page[0].Metadata["i"] == "" || !maps.Equal(page[0].Metadata, whole.Metadata) || !page[0].CreatedAt.Equal(whole.CreatedAt) {
		t.Errorf("in a page: %+v, by itself: %+v", page[0], whole)
	}
	// Its last one may be gone when the next page is asked for.
	page, err = st.ListSandboxPage(ctx, store.SandboxPage{OwnerID: "o1", Limit: 5})
	must(t, err)
	last := page[4]
	next := store.SandboxPage{OwnerID: "o1", Limit: 5, After: store.SandboxCursor{CreatedAt: last.CreatedAt, ID: last.ID}}
	before, err := st.ListSandboxPage(ctx, next)
	must(t, err)
	must(t, st.DeleteSandbox(ctx, last.ID))
	after, err := st.ListSandboxPage(ctx, next)
	must(t, err)
	if len(before) != 5 || !slices.Equal(ids(before), ids(after)) {
		t.Errorf("the page after %s: %v, once that is deleted %v", last.ID, ids(before), ids(after))
	}

	// Lost and deleted ones no longer count.
	for _, sb := range before[:3] {
		_, err := st.MarkSandboxLost(ctx, sb.ID, "")
		must(t, err)
	}
	_, err = st.MarkSandboxLost(ctx, "alone", "")
	must(t, err)
	check()
	if counts, err = st.LoadByNode(ctx); err != nil || counts["n3"] != (store.NodeLoad{}) {
		t.Errorf("a node with only a lost sandbox counts %+v, %v", counts["n3"], err)
	}
}

func ids(list []store.Sandbox) []string {
	out := []string{}
	for _, sb := range list {
		out = append(out, sb.ID)
	}
	return out
}

// Only what runs may send, and only the limit of its owner says how much.
func testNoteStates(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
	for _, n := range []string{"a", "b"} {
		must(t, st.UpsertNode(ctx, store.Node{ID: n, Runtime: "local", State: "ready", Features: "move"}))
	}
	says, want := map[string]string{"unknown": "running"}, map[string]string{}
	add := func(id, node, state, told, after string) {
		t.Helper()
		must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o1", TemplateID: "base", NodeID: node, State: state, MemoryMiB: 1024, VCPUs: 1}))
		if want[id] = after; told != "" {
			says[id] = told
		}
	}
	add("slept", "a", "running", "hibernated", "hibernated")
	add("slept2", "a", "paused", "hibernated", "hibernated")
	add("woke", "a", "hibernated", "running", "running")
	add("woke2", "a", "hibernated", "paused", "paused")
	add("same", "a", "hibernated", "hibernated", "hibernated")
	add("paused", "a", "running", "paused", "running") // takes the same room
	add("busy", "a", "running", "", "running")         // the node says nothing of it
	add("creating", "a", "creating", "hibernated", "creating")
	add("lost", "a", "lost", "running", "lost")
	add("nonsense", "a", "hibernated", "destroyed", "hibernated")
	add("other", "b", "running", "hibernated", "running") // of another node
	add("moving", "a", "running", "hibernated", "running")
	must(t, st.BeginMove(ctx, "moving", "m", "a", "b"))
	check := func(what string) {
		t.Helper()
		for id, state := range want {
			if sb, err := st.GetSandbox(ctx, id); err != nil || sb.State != state {
				t.Errorf("%s: %s is %q, want %q (%v)", what, id, sb.State, state, err)
			}
		}
	}
	must(t, st.NoteStates(ctx, "a", nil))
	must(t, st.NoteStates(ctx, "a", says))
	check("a few")
	load, err := st.LoadByNode(ctx)
	must(t, err)
	if got := load["a"].Taken.MemoryMiB; got != 6<<10 { // woke, woke2, paused, busy, creating, moving
		t.Errorf("%d MiB are taken", got)
	}
	// All of a big node.
	for i := range 200 {
		says[fmt.Sprint("none", i)] = "running"
	}
	says["slept"], want["slept"] = "running", "running"
	says["woke"], want["woke"] = "hibernated", "hibernated"
	must(t, st.NoteStates(ctx, "a", says))
	check("many")
}

func testEgressByNode(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	for _, n := range []string{"a", "b", "c"} {
		must(t, st.UpsertNode(ctx, store.Node{ID: n, Runtime: "local", State: "ready"}))
	}
	limit := func(owner string, l store.OwnerLimits) {
		t.Helper()
		_, err := st.SetOwner(ctx, owner, store.OwnerChange{Limits: &l})
		must(t, err)
	}
	limit("o1", store.OwnerLimits{EgressRate: &proto.EgressRate{BytesPerSec: 5 << 30}})
	limit("o2", store.OwnerLimits{EgressRate: &proto.EgressRate{BytesPerSec: 1000}, CPU: "shared"})
	limit("o3", store.OwnerLimits{CPU: "shared"})
	for i, on := range []struct{ owner, node, state string }{
		{"o1", "a", "running"}, {"o1", "a", "running"}, {"o1", "a", "paused"}, {"o1", "b", "hibernated"}, {"o2", "a", "running"},
		{"o2", "b", "running"}, {"o3", "c", "running"}, {"nobody", "c", "running"}, {"o2", "", "running"},
	} {
		sb := ownedSandbox(fmt.Sprint("s", i), on.owner)
		sb.NodeID, sb.State = on.node, on.state
		must(t, st.CreateSandbox(ctx, sb))
	}
	got, err := st.EgressByNode(ctx)
	must(t, err)
	if want := (map[string]int64{"a": 10<<30 + 1000, "b": 1000}); !maps.Equal(got, want) {
		t.Errorf("egress by node: %v, want %v", got, want)
	}
	must(t, st.DeleteSandbox(ctx, "s5"))
	if got, err = st.EgressByNode(ctx); err != nil || got["b"] != 0 {
		t.Errorf("a deleted sandbox still sends: %v %v", got, err)
	}
}

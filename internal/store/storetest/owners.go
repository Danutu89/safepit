package storetest

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func limit(n int) *int { return &n }

func ownedSandbox(id, owner string) store.Sandbox {
	return store.Sandbox{ID: id, OwnerID: owner, TemplateID: "t1", NodeID: "n1", Runtime: "local", State: "running",
		VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}
}

func ownersReady(t *testing.T, st store.Store) store.SandboxQuotaStore {
	t.Helper()
	must(t, st.UpsertTemplate(t.Context(), store.Template{ID: "t1", Name: "t1"}))
	for _, id := range []string{"n1", "n2"} {
		must(t, st.UpsertNode(t.Context(), store.Node{ID: id, URL: "http://" + id, Runtime: "local", TokenHash: "h", State: "ready", Features: "a,b", LastHeartbeat: us(time.Now())}))
	}
	return st.(store.SandboxQuotaStore)
}

func testOwners(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, start := t.Context(), us(time.Now())
	ownersReady(t, st)
	if n, err := st.GetNode(ctx, "n1"); err != nil || n.Features != "a,b" {
		t.Fatalf("the features of a node: %+v %v", n, err)
	}
	_, err := st.GetOwner(ctx, "nobody")
	wantNotFound(t, err)
	_, err = st.ResumeOwner(ctx, "nobody", start)
	wantNotFound(t, err)

	// Owners from before the table are there by what they have.
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "Bkey", Hash: "h1", CreatedAt: start.Add(-time.Hour)}))
	sb := ownedSandbox("s1", "asandbox")
	sb.CreatedAt = start.Add(-2 * time.Hour)
	must(t, st.CreateSandbox(ctx, sb))
	o, err := st.GetOwner(ctx, "asandbox")
	must(t, err)
	if o.ID != "asandbox" || !o.CreatedAt.Equal(sb.CreatedAt) || o.Suspension != nil || o.Limits != (store.OwnerLimits{}) {
		t.Fatalf("%+v", o)
	}
	k, err := st.LookupAPIKey(ctx, "h1")
	must(t, err)
	if k.Owner != nil {
		t.Fatalf("nothing was decided about %+v", k.Owner)
	}

	o, err = st.SetOwner(ctx, "Bkey", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: limit(3), MaxStorageMiB: limit(0)}, Default: &store.OwnerDefault{Template: "t1"}})
	must(t, err)
	if *o.Limits.MaxSandboxes != 3 || !o.CreatedAt.Equal(start.Add(-time.Hour)) || o.UpdatedAt.Before(start) {
		t.Fatalf("%+v", o)
	}
	o, err = st.SetOwner(ctx, "Bkey", store.OwnerChange{Limits: &store.OwnerLimits{MaxDiskMiBPerSandbox: limit(-1)}})
	must(t, err)
	if o.Limits.MaxSandboxes != nil || *o.Limits.MaxDiskMiBPerSandbox != -1 || o.DefaultTemplate != "t1" {
		t.Fatalf("limits are replaced whole, and nothing else is: %+v", o)
	}
	k, err = st.LookupAPIKey(ctx, "h1")
	must(t, err)
	if k.Owner == nil || k.Owner.DefaultTemplate != "t1" || *k.Owner.Limits.MaxDiskMiBPerSandbox != -1 {
		t.Fatalf("the owner of a key: %+v", k.Owner)
	}

	// A snapshot of somebody else, or that isn't ready, is nobody's default.
	for _, sn := range []store.Snapshot{{ID: "theirs", OwnerID: "x", State: "ready"}, {ID: "early", OwnerID: "Bkey", State: "creating"}, {ID: "good", OwnerID: "Bkey", State: "ready"}} {
		sn.Name, sn.NodeID, sn.Runtime, sn.TemplateID = sn.ID, "n1", "local", "t1"
		must(t, st.CreateSnapshot(ctx, sn, 0))
	}
	for _, id := range []string{"theirs", "early", "none"} {
		_, err = st.SetOwner(ctx, "Bkey", store.OwnerChange{Default: &store.OwnerDefault{Snapshot: id}})
		wantConflict(t, err)
	}
	o, err = st.SetOwner(ctx, "Bkey", store.OwnerChange{Default: &store.OwnerDefault{Snapshot: "good", Size: store.Size{VCPUs: 2, MemoryMiB: 1024, DiskMiB: 8192}}})
	must(t, err)
	if o.DefaultSnapshot != "good" || o.DefaultTemplate != "" {
		t.Fatalf("%+v", o)
	}
	k, err = st.LookupAPIKey(ctx, "h1")
	must(t, err)
	if k.Owner.DefaultSize != (store.Size{VCPUs: 2, MemoryMiB: 1024, DiskMiB: 8192}) || k.Owner.DefaultSize != o.DefaultSize {
		t.Fatalf("the size of the default: %+v and %+v", k.Owner.DefaultSize, o.DefaultSize)
	}
	o, err = st.SetOwner(ctx, "Bkey", store.OwnerChange{Default: &store.OwnerDefault{}})
	must(t, err)
	if o.DefaultSnapshot != "" || o.DefaultSize != (store.Size{}) {
		t.Fatalf("%+v", o)
	}

	_, err = st.SuspendOwner(ctx, "new", "why", start)
	must(t, err)
	list := func(p store.OwnerPage) (ids []string) {
		t.Helper()
		l, err := st.ListOwners(ctx, p)
		must(t, err)
		for _, o := range l {
			ids = append(ids, o.ID)
		}
		return ids
	}
	yes, no := true, false
	for _, c := range []struct {
		page store.OwnerPage
		want []string
	}{ // capitals first, whatever the database makes of them
		{store.OwnerPage{Limit: 9}, []string{"Bkey", "asandbox", "new"}},
		{store.OwnerPage{Limit: 1, After: "Bkey"}, []string{"asandbox"}},
		{store.OwnerPage{Limit: 9, After: "new"}, nil},
		{store.OwnerPage{Limit: 9, Suspended: &yes}, []string{"new"}},
		{store.OwnerPage{Limit: 9, Suspended: &no}, []string{"Bkey", "asandbox"}},
	} {
		if got := list(c.page); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.page, got, c.want)
		}
	}
	must(t, st.DeleteSandbox(ctx, "s1"))
	if got := list(store.OwnerPage{Limit: 9}); slices.Contains(got, "asandbox") {
		t.Errorf("an owner of nothing is still there: %v", got)
	}
}

func wantLimit(t *testing.T, err error, name string) *store.LimitError {
	t.Helper()
	var le *store.LimitError
	if !errors.As(err, &le) || le.Name != name || le.Error() == "" {
		t.Fatalf("want the limit %s, got %v", name, err)
	}
	return le
}

func testOwnerLimits(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs := ownersReady(t, st)
	set := func(l store.OwnerLimits) {
		t.Helper()
		_, err := st.SetOwner(ctx, "o", store.OwnerChange{Limits: &l})
		must(t, err)
	}
	create := func(id string, change func(*store.Sandbox)) error {
		sb := ownedSandbox(id, "o")
		if change != nil {
			change(&sb)
		}
		return qs.CreateSandboxWithQuota(ctx, sb, store.Quota{Owner: 1})
	}
	var qe *store.QuotaError
	// The limit of the owner wins over the one of the server, both ways.
	set(store.OwnerLimits{MaxSandboxes: limit(2)})
	must(t, create("a", nil))
	must(t, create("b", nil))
	if err := create("c", nil); !errors.As(err, &qe) || qe.Max != 2 || qe.Used != 2 || qe.Key {
		t.Fatalf("a third of two: %v", err)
	}
	set(store.OwnerLimits{MaxSandboxes: limit(store.NoLimit)})
	must(t, create("c", nil))
	set(store.OwnerLimits{MaxSandboxes: limit(0)})
	if err := create("d", nil); !errors.As(err, &qe) || qe.Max != 0 {
		t.Fatalf("one of none: %v", err)
	}
	set(store.OwnerLimits{})
	if err := create("d", nil); !errors.As(err, &qe) || qe.Max != 1 {
		t.Fatalf("without a limit of its own, the one of the server: %v", err)
	}
	// Those of others are theirs.
	other := ownedSandbox("other", "o2")
	must(t, qs.CreateSandboxWithQuota(ctx, other, store.Quota{Owner: 1}))

	set(store.OwnerLimits{MaxSandboxes: limit(-1), MaxVCPUsPerSandbox: limit(2), MaxMemoryMiBPerSandbox: limit(1024), MaxDiskMiBPerSandbox: limit(8192)})
	must(t, create("most", func(sb *store.Sandbox) { sb.VCPUs, sb.MemoryMiB, sb.DiskMiB = 2, 1024, 8192 }))
	le := wantLimit(t, create("d", func(sb *store.Sandbox) { sb.VCPUs = 3 }), store.LimitVCPUs)
	if le.Max != 2 || le.Asked != 3 {
		t.Fatalf("%+v", le)
	}
	wantLimit(t, create("d", func(sb *store.Sandbox) { sb.MemoryMiB = 1025 }), store.LimitMemory)
	wantLimit(t, create("d", func(sb *store.Sandbox) { sb.DiskMiB = 8193 }), store.LimitDisk)
	// All or none.
	big := ownedSandbox("f2", "o")
	big.VCPUs = 3
	wantLimit(t, qs.CreateSandboxesWithQuota(ctx, []store.Sandbox{ownedSandbox("f1", "o"), big}, store.Quota{}), store.LimitVCPUs)
	_, err := st.GetSandbox(ctx, "f1")
	wantNotFound(t, err)
}

func testOwnerStorage(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs := ownersReady(t, st)
	set := func(mib int) {
		t.Helper()
		_, err := st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxStorageMiB: limit(mib), MaxDiskMiBPerSandbox: limit(5000)}})
		must(t, err)
	}
	snap := func(id string, bytes int64, image string) error {
		sn := store.Snapshot{ID: id, OwnerID: "o", Name: id, NodeID: "n1", Runtime: "local", TemplateID: "t1", State: "creating", Image: image}
		if err := st.CreateSnapshot(ctx, sn, 0); err != nil {
			return err
		}
		sn.State, sn.SizeBytes, sn.DiskMiB = "ready", bytes, 6000
		return st.FinishSnapshot(ctx, sn)
	}
	use := func(want store.OwnerUse) {
		t.Helper()
		u, err := st.UseOfOwner(ctx, "o")
		must(t, err)
		if u != want {
			t.Fatalf("in use %+v, want %+v", u, want)
		}
	}
	set(0)
	wantLimit(t, snap("none", 1, ""), store.LimitStorage)
	must(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("a", "o"), store.Quota{})) // 0 forbids snapshots, not sandboxes
	use(store.OwnerUse{Sandboxes: 1})

	set(10)
	must(t, snap("six", 6<<20, ""))
	le := wantLimit(t, snap("five", 5<<20, ""), store.LimitStorage)
	if le.Max != 10 || le.Used != 6 || le.Asked != 5 {
		t.Fatalf("%+v", le)
	}
	sn, err := st.GetSnapshot(ctx, "o", "five")
	must(t, err)
	if sn.State != "error" || sn.Error != le.Error() || sn.SizeBytes != 0 {
		t.Fatalf("one that didn't fit: %+v", sn)
	}
	wantLimit(t, snap("image", 1, "docker.io/x"), store.LimitDisk) // of 6000 MiB
	must(t, snap("four", 4<<20, ""))
	use(store.OwnerUse{Sandboxes: 1, Snapshots: 4, SnapshotBytes: 10 << 20})
	wantLimit(t, snap("more", 1, ""), store.LimitStorage)
	wantLimit(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("b", "o"), store.Quota{}), store.LimitStorage)

	// What sleeps counts too, and may go over.
	must(t, st.SetStoredBytes(ctx, "n1", map[string]int64{"a": 3 << 20, "unknown": 5}))
	use(store.OwnerUse{Sandboxes: 1, Snapshots: 4, SnapshotBytes: 10 << 20, AsleepBytes: 3 << 20})
	must(t, st.DeleteSnapshot(ctx, "six"))
	must(t, qs.CreateSandboxWithQuota(ctx, ownedSandbox("b", "o"), store.Quota{}))
	must(t, st.SetStoredBytes(ctx, "n2", nil)) // of another node
	use(store.OwnerUse{Sandboxes: 2, Snapshots: 3, SnapshotBytes: 4 << 20, AsleepBytes: 3 << 20})
	must(t, st.SetStoredBytes(ctx, "n1", map[string]int64{"b": 1}))
	use(store.OwnerUse{Sandboxes: 2, Snapshots: 3, SnapshotBytes: 4 << 20, AsleepBytes: 1})
	must(t, st.DeleteSandbox(ctx, "b"))
	use(store.OwnerUse{Sandboxes: 1, Snapshots: 3, SnapshotBytes: 4 << 20})

	// Many at once, some deleted, one on another node.
	many := map[string]int64{}
	for i := range 250 {
		sb := ownedSandbox(fmt.Sprintf("many%03d", i), "many")
		if i == 3 {
			sb.NodeID = "n2"
		}
		must(t, st.CreateSandbox(ctx, sb))
		many[sb.ID] = 1 << 33
	}
	for _, id := range []string{"many001", "many120"} {
		must(t, st.DeleteSandbox(ctx, id))
	}
	must(t, st.SetStoredBytes(ctx, "n1", many))
	u, err := st.UseOfOwner(ctx, "many")
	must(t, err)
	if want := (store.OwnerUse{Sandboxes: 248, AsleepBytes: 247 << 33}); u != want {
		t.Fatalf("many at once: %+v, want %+v", u, want)
	}
}

// Whatever comes together, no limit is exceeded, and nothing starts after a
// suspension that was answered.
func testOwnerLimitsConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	qs := ownersReady(t, st)
	_, err := st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: limit(3), MaxStorageMiB: limit(10)}})
	must(t, err)
	each := func(n int, f func(int) error) (done int) {
		t.Helper()
		var ok atomic.Int64
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := f(i)
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, store.ErrQuotaExceeded), errors.As(err, new(*store.LimitError)), errors.As(err, new(*store.SuspendedError)):
				default:
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		return int(ok.Load())
	}
	if n := each(8, func(i int) error {
		return qs.CreateSandboxWithQuota(ctx, ownedSandbox(fmt.Sprint("s", i), "o"), store.Quota{})
	}); n != 3 {
		t.Errorf("%d sandboxes of 3", n)
	}
	sn := func(i int) store.Snapshot {
		return store.Snapshot{ID: fmt.Sprint("sn", i), OwnerID: "o", Name: fmt.Sprint("sn", i), NodeID: "n1", Runtime: "local", TemplateID: "t1", State: "creating"}
	}
	for i := range 6 {
		must(t, st.CreateSnapshot(ctx, sn(i), 0))
	}
	if n := each(6, func(i int) error {
		done := sn(i)
		done.State, done.SizeBytes = "ready", 4<<20
		return st.FinishSnapshot(ctx, done)
	}); n != 2 {
		t.Errorf("%d snapshots of 4 MiB in 10", n)
	}

	_, err = st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{}})
	must(t, err)
	var answered atomic.Bool
	each(12, func(i int) error {
		if i == 6 {
			_, err := st.SuspendOwner(ctx, "o", "r", time.Now())
			answered.Store(true)
			return err
		}
		late := answered.Load()
		err := qs.CreateSandboxWithQuota(ctx, ownedSandbox(fmt.Sprint("late", i), "o"), store.Quota{})
		if late && err == nil {
			t.Error("a sandbox was made after the suspension")
		}
		return err
	})
}

func testSuspension(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, start := t.Context(), us(time.Now())
	qs := ownersReady(t, st)
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k", OwnerID: "o", Hash: "h"}))
	end := start.Add(time.Hour)
	ending := ownedSandbox("a", "o")
	ending.ExpiresAt = &end
	lost := ownedSandbox("lost", "o")
	lost.State = "lost"
	failed := ownedSandbox("failed", "o") // it will be deleted, sooner or later
	failed.State, failed.ExpiresAt = "error", &end
	theirs := ownedSandbox("theirs", "o2")
	theirs.ExpiresAt = &end
	for _, sb := range []store.Sandbox{ending, ownedSandbox("b", "o"), lost, failed, theirs} {
		must(t, st.CreateSandbox(ctx, sb))
	}
	unsettled := func(want ...string) {
		t.Helper()
		l, err := st.ListUnsettled(ctx)
		must(t, err)
		var got []string
		for _, sb := range l {
			got = append(got, sb.ID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("unsettled %v, want %v", got, want)
		}
	}
	pending := func(want ...string) {
		t.Helper()
		l, err := st.PendingSuspended(ctx, "o", 100)
		must(t, err)
		if !slices.Equal(l, want) {
			t.Fatalf("pending %v, want %v", l, want)
		}
	}
	unsettled()
	o, err := st.SuspendOwner(ctx, "o", "first", start)
	must(t, err)
	if o.Suspension == nil || o.Suspension.Reason != "first" || !o.Suspension.Since.Equal(start) {
		t.Fatalf("%+v", o.Suspension)
	}
	o, err = st.SuspendOwner(ctx, "o", "second", start.Add(time.Minute))
	must(t, err)
	if o.Suspension.Reason != "second" || !o.Suspension.Since.Equal(start) {
		t.Fatalf("suspended again: %+v", o.Suspension)
	}
	ids, err := st.SuspendedOwners(ctx)
	must(t, err)
	if !slices.Equal(ids, []string{"o"}) {
		t.Fatalf("suspended: %v", ids)
	}
	k, err := st.LookupAPIKey(ctx, "h")
	must(t, err)
	if k.Owner == nil || k.Owner.Suspension == nil || k.Owner.Suspension.Reason != "second" {
		t.Fatalf("its key says %+v", k.Owner)
	}
	for id, want := range map[string]bool{"a": true, "theirs": false} {
		sb, err := st.GetSandbox(ctx, id)
		must(t, err)
		if (sb.OwnerSuspendedAt != nil) != want {
			t.Fatalf("%s: suspended at %v", id, sb.OwnerSuspendedAt)
		}
	}
	var se *store.SuspendedError
	if err := qs.CreateSandboxWithQuota(ctx, ownedSandbox("c", "o"), store.Quota{}); !errors.As(err, &se) || se.Reason != "second" {
		t.Fatalf("a sandbox for a suspended owner: %v", err)
	}
	if err := st.CreateSnapshot(ctx, store.Snapshot{ID: "sn", OwnerID: "o", Name: "sn", NodeID: "n1", TemplateID: "t1", State: "creating"}, 0); !errors.As(err, &se) {
		t.Fatalf("a snapshot for a suspended owner: %v", err)
	}

	unsettled("a", "b")
	pending("a", "b")
	must(t, st.MarkSuspended(ctx, "a", "n1", "", store.SuspendedOnNode))
	wantConflict(t, st.MarkSuspended(ctx, "a", "n1", "", store.SuspendedOnNode))
	wantConflict(t, st.MarkSuspended(ctx, "b", "n2", "", store.SuspendedOnNode))
	wantNotFound(t, st.MarkSuspended(ctx, "none", "n1", "", store.SuspendedOnNode))
	unsettled("b")
	pending("b")
	// On another node nobody was told.
	a, err := st.GetSandbox(ctx, "a")
	must(t, err)
	must(t, st.UpdateSandbox(ctx, a))
	pending("b")
	a.NodeID = "n2"
	must(t, st.UpdateSandbox(ctx, a))
	pending("a", "b")
	must(t, st.MarkSuspended(ctx, "a", "n2", "", store.SuspendedPaused))

	o, err = st.ResumeOwner(ctx, "o", start.Add(90*time.Minute))
	must(t, err)
	if o.Suspension != nil {
		t.Fatalf("%+v", o)
	}
	_, err = st.ResumeOwner(ctx, "o", start.Add(9*time.Hour)) // moves nothing more
	must(t, err)
	for id, want := range map[string]time.Time{"a": end.Add(90 * time.Minute), "failed": end, "theirs": end} {
		sb, err := st.GetSandbox(ctx, id)
		must(t, err)
		if sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(want) || sb.OwnerSuspendedAt != nil {
			t.Fatalf("%s ends at %v, want %v", id, sb.ExpiresAt, want)
		}
	}
	unsettled("a")
	pending()
	must(t, st.MarkSuspended(ctx, "a", "n2", store.SuspendedPaused, ""))
	unsettled()
}

package storetest

import (
	"errors"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func total(id string, hour time.Time, ms int64) store.UsageTotal {
	return store.UsageTotal{SandboxID: id, Hour: hour, VCPUs: 2, MemoryMiB: 512, Used: store.Used{ActiveMs: ms, BytesIn: 2 * ms, BytesOut: 3 * ms}}
}

// sums is q without a limit that matters.
func sums(t *testing.T, st store.UsageStore, q store.UsageQuery) []store.UsageItem {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 1000
	}
	l, err := st.SumUsage(t.Context(), q)
	must(t, err)
	if l == nil {
		t.Fatal("nil, not an empty list")
	}
	return l
}

func usageReady(t *testing.T, st store.Store) store.UsageStore {
	t.Helper()
	ownersReady(t, st)
	for id, owner := range map[string]string{"s1": "a", "s2": "a", "s3": "B"} {
		sb := ownedSandbox(id, owner)
		sb.DiskMiB = 0 // see testDiskUsage
		must(t, st.CreateSandbox(t.Context(), sb))
	}
	return st.(store.UsageStore)
}

func testUsageHours(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, us := t.Context(), usageReady(t, st)
	now := time.Date(2027, 1, 10, 9, 30, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour)
	all := store.UsageQuery{From: hour.Add(-72 * time.Hour), To: hour.Add(24 * time.Hour)}
	add := func(source string, at time.Time, totals ...store.UsageTotal) {
		t.Helper()
		must(t, us.AddUsage(ctx, store.UsageSource{Name: source}, totals, at))
	}
	ms := func(q store.UsageQuery) (n int64) {
		t.Helper()
		for _, it := range sums(t, us, q) {
			n += it.ActiveMs
		}
		return n
	}
	add("n1/x", now, total("s1", hour, 1000), total("nobody", hour, 5))
	add("n1/x", now, total("s1", hour, 1000)) // again
	add("n1/x", now, total("s1", hour, 400))  // out of order
	add("n1/x", now, total("s1", hour, 1500))
	add("n1/y", now, total("s1", hour, 100)) // the node lost its count and began another
	add("n2/x", now, total("s1", hour, 10))  // it moved
	if got := ms(all); got != 1610 {
		t.Fatalf("counted %d", got)
	}
	want := store.UsageItem{OwnerID: "a", Used: store.Used{ActiveMs: 1610, BytesIn: 3220, BytesOut: 4830}, VCPUMs: 3220, MemoryMiBSec: 768 + 51 + 5}
	if got := sums(t, us, all); !slices.Equal(got, []store.UsageItem{want}) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	u, err := us.UsageOfSandbox(ctx, "s1")
	must(t, err)
	if u.Used != want.Used || !u.At.Equal(now) {
		t.Fatalf("%+v", u)
	}
	if u, err = us.UsageOfSandbox(ctx, "s2"); err != nil || u != (store.SandboxUsed{}) {
		t.Fatalf("%+v %v", u, err)
	}

	// Another size counts for itself.
	big := total("s2", hour, 1000)
	big.VCPUs, big.MemoryMiB = 4, 1024
	add("n1/x", now, total("s2", hour, 1000), big)
	add("n1/x", now, total("s3", hour.Add(-10*time.Hour), 50), total("s3", hour, 7))
	split := store.UsageQuery{From: all.From, To: all.To, BySandbox: true, Per: time.Hour}
	got := sums(t, us, split)
	type row struct {
		owner, sandbox string
		start          time.Time
		ms, vcpu       int64
	}
	var rows []row
	for _, it := range got {
		rows = append(rows, row{it.OwnerID, it.SandboxID, it.Start, it.ActiveMs, it.VCPUMs})
	}
	if want := []row{ // the order of bytes: B comes before a
		{"B", "s3", hour.Add(-10 * time.Hour), 50, 100}, {"B", "s3", hour, 7, 14},
		{"a", "s1", hour, 1610, 3220}, {"a", "s2", hour, 2000, 6000},
	}; !slices.Equal(rows, want) {
		t.Fatalf("%+v\nwant %+v", rows, want)
	}
	// In pages, whatever they are split by.
	for _, q := range []store.UsageQuery{split, {From: all.From, To: all.To}, {From: all.From, To: all.To, Per: 24 * time.Hour}, {From: all.From, To: all.To, BySandbox: true}} {
		whole := sums(t, us, q)
		var paged []store.UsageItem
		for q.Limit = 1; ; {
			page := sums(t, us, q)
			if len(page) == 0 {
				break
			}
			paged = append(paged, page...)
			q.After = &page[len(page)-1]
		}
		if !slices.Equal(paged, whole) {
			t.Fatalf("%+v\nin pages %+v", whole, paged)
		}
	}
	days := sums(t, us, store.UsageQuery{From: all.From, To: all.To, Owner: "B", Per: 24 * time.Hour})
	if len(days) != 2 || !days[1].Start.Equal(hour.Truncate(24*time.Hour)) || !days[0].Start.Equal(days[1].Start.Add(-24*time.Hour)) {
		t.Fatalf("by day: %+v", days)
	}
	if n := ms(store.UsageQuery{From: all.From, To: all.To, SandboxID: "s3"}); n != 57 {
		t.Fatalf("one sandbox: %d", n)
	}
	if n := ms(store.UsageQuery{From: all.From, To: hour}); n != 50 {
		t.Fatalf("up to the hour: %d", n)
	}

	// Late: the hour is final, the rest counts where it still can.
	old := hour.Add(-10 * time.Hour)
	later := old.Add(time.Hour + store.UsageGrace)
	if !store.UsageFinalBefore(later).Equal(old.Add(time.Hour)) || !store.UsageFinalBefore(later.Add(-1)).Equal(old) {
		t.Fatal("final 24 hours after its end")
	}
	period := store.UsageQuery{From: old, To: old.Add(time.Hour)}
	add("n1/x", later, total("s3", old, 80), total("s2", old, 9))
	if n := ms(period); n != 50 {
		t.Fatalf("a final hour changed: %d", n)
	}
	if n := ms(store.UsageQuery{From: old.Add(time.Hour), To: old.Add(2 * time.Hour)}); n != 30+9 {
		t.Fatalf("the hour after has %d", n)
	}
	add("n1/x", later, total("s3", old, 80), total("s2", old, 9)) // again
	// And from a node whose clock is ahead.
	add("n1/x", later, total("s3", later.Add(9999*time.Hour), 11))
	if n := ms(store.UsageQuery{From: later.Truncate(time.Hour), To: later.Add(time.Hour).Truncate(time.Hour)}); n != 11 {
		t.Fatalf("a clock that is ahead: %d", n)
	}
	if u, err := us.UsageOfSandbox(ctx, "s3"); err != nil || u.ActiveMs != 80+7+11 {
		t.Fatalf("%+v %v", u, err)
	}

	// The count outlives the sandbox.
	must(t, st.DeleteSandbox(ctx, "s3"))
	add("n1/x", later, total("s3", hour, 8))
	if n := ms(store.UsageQuery{From: all.From, To: later.Add(time.Hour).Truncate(time.Hour), Owner: "B"}); n != 80+8+11 {
		t.Fatalf("after its end: %d", n)
	}
}

func testUsagePruned(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, us := t.Context(), usageReady(t, st)
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	at := func(hours int) time.Time { return hour.Add(-time.Duration(hours) * time.Hour) }
	for _, h := range []int{100, 60, 30, 0} {
		must(t, us.AddUsage(ctx, store.UsageSource{Name: "n1/x"}, []store.UsageTotal{total("s1", at(h), 10)}, at(h)))
	}
	must(t, us.AddUsage(ctx, store.UsageSource{Name: "n1/x"}, []store.UsageTotal{total("s1", at(90), 10)}, now)) // the node may say it again
	prune := func(keep, want int) {
		t.Helper()
		got, err := st.(store.HistoryStore).PruneHistory(ctx, now.Add(-time.Duration(keep)*time.Hour))
		must(t, err)
		if got != (store.Pruned{Hours: int64(want)}) {
			t.Fatalf("pruned %+v, want %d hours", got, want)
		}
	}
	prune(200, 0)
	if l := sums(t, us, store.UsageQuery{From: at(500), To: at(-1)}); l[0].ActiveMs != 50 {
		t.Fatalf("%+v", l)
	}
	prune(48, 2)
	prune(48, 0)
	_, err := us.SumUsage(ctx, store.UsageQuery{From: at(49), To: at(0), Limit: 1})
	var gone *store.UsagePrunedError
	if !errors.As(err, &gone) || !gone.KeptFrom.Equal(at(48)) {
		t.Fatalf("a period that isn't whole: %v", err)
	}
	if l := sums(t, us, store.UsageQuery{From: at(48), To: at(-1)}); l[0].ActiveMs != 30 {
		t.Fatalf("%+v", l)
	}
	prune(0, 1) // the hours that may still change stay
	if l := sums(t, us, store.UsageQuery{From: at(24), To: at(-1)}); l[0].ActiveMs != 20 {
		t.Fatalf("%+v", l)
	}
	must(t, us.AddUsage(ctx, store.UsageSource{Name: "n1/x"}, []store.UsageTotal{total("s1", at(90), 10)}, now))
	if u, err := us.UsageOfSandbox(ctx, "s1"); err != nil || u.ActiveMs != 20 {
		t.Fatalf("what was pruned came back: %+v %v", u, err)
	}
}

// Whatever order the reports come in, and however many replicas take them at
// once, the sum is what the nodes counted, and what was final stays.
func testUsageConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, us := t.Context(), usageReady(t, st)
	base := time.Now().UTC().Truncate(time.Hour)
	rng := rand.New(rand.NewSource(1))
	type report struct {
		source string
		totals []store.UsageTotal
		at     time.Time
	}
	var reports []report
	var want int64
	for _, source := range []string{"n1/x", "n2/x"} {
		counted := map[time.Time]int64{}
		for step := range 40 {
			at := base.Add(time.Duration(step) * time.Hour)
			counted[at] += int64(rng.Intn(1000))
			back := at.Add(-time.Duration(rng.Intn(36)) * time.Hour) // of a node that was away
			counted[back] += int64(rng.Intn(1000))
			r := report{source: source, at: at.Add(time.Minute)}
			for h, ms := range counted {
				r.totals = append(r.totals, total("s1", h, ms))
			}
			reports = append(reports, r, r)
		}
		for _, ms := range counted {
			want += ms
		}
	}
	slices.SortStableFunc(reports, func(a, b report) int { return a.at.Compare(b.at) })
	final := map[time.Time]int64{}
	for len(reports) > 0 {
		n := min(8, len(reports))
		batch := reports[:n]
		reports = reports[n:]
		if n == 8 { // but for the last ones, which have to come
			rng.Shuffle(n, func(i, j int) { batch[i], batch[j] = batch[j], batch[i] })
		}
		var wg sync.WaitGroup
		var latest time.Time
		for _, r := range batch {
			if r.at.After(latest) {
				latest = r.at
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := us.AddUsage(ctx, store.UsageSource{Name: r.source}, r.totals, r.at); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		before := store.UsageFinalBefore(latest)
		now := map[time.Time]int64{}
		for _, it := range sums(t, us, store.UsageQuery{From: base.Add(-1000 * time.Hour), To: before, Per: time.Hour}) {
			now[it.Start] = it.ActiveMs
		}
		for h, ms := range final {
			if now[h] != ms {
				t.Fatalf("%s was final with %d, now it has %d", h, ms, now[h])
			}
		}
		final = now
	}
	u, err := us.UsageOfSandbox(ctx, "s1")
	must(t, err)
	if u.ActiveMs != want || u.BytesOut != 3*want {
		t.Fatalf("counted %+v, want %d", u, want)
	}
}

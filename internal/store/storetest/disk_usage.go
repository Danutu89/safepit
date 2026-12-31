package storetest

import (
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// testDiskUsage: a disk counts from the create to the delete, however the
// sandbox is, but not while it is lost, and what has passed stays as it is.
// The store writes the time of the machine, and the questions are from later.
func testDiskUsage(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, us := t.Context(), st.(store.UsageStore)
	ownersReady(t, st)
	began := time.Now()
	hour := began.UTC().Truncate(time.Hour)
	ask := func(after time.Duration, q store.UsageQuery) []store.UsageItem {
		t.Helper()
		q.Now = began.Add(after)
		if q.To.IsZero() {
			q.From, q.To = hour, hour.Add(200*time.Hour)
		}
		return sums(t, us, q)
	}
	// is wants so many MiB for that long, give or take what the test takes.
	is := func(what string, l []store.UsageItem, i int, mib int64, d time.Duration) {
		t.Helper()
		want, slack := mib*int64(d/time.Second), mib*int64(time.Since(began)/time.Second+2)
		if i >= len(l) || l[i].DiskMiBSec < want-slack || l[i].DiskMiBSec > want+slack {
			t.Errorf("%s: %+v, want %d MiB·s in [%d]", what, l, want, i)
		}
	}
	a, b, big := ownedSandbox("s1", "a"), ownedSandbox("s2", "a"), ownedSandbox("s3", "B")
	big.DiskMiB = 10240
	for _, sb := range []store.Sandbox{a, b, big} {
		must(t, st.CreateSandbox(ctx, sb))
	}
	l := ask(10*time.Hour, store.UsageQuery{})
	is("the order of bytes", l, 0, 10240, 10*time.Hour)
	is("two disks", l, 1, 8192, 10*time.Hour)
	if len(l) != 2 || l[0].OwnerID != "B" || l[1].OwnerID != "a" || l[0].Used != (store.Used{}) {
		t.Fatalf("%+v", l)
	}

	// Asleep it counts as well, and with another size as that.
	a.State = "paused"
	must(t, st.UpdateSandbox(ctx, a))
	a.State = "hibernated"
	must(t, st.UpdateSandbox(ctx, a))
	is("asleep", ask(10*time.Hour, store.UsageQuery{}), 1, 8192, 10*time.Hour)
	must(t, st.(store.OwnerStore).SetSandboxSize(ctx, "s1", 1, 512, 20480))
	must(t, st.(store.OwnerStore).SetSandboxSize(ctx, "s1", 2, 1024, 20480)) // the disk stays
	is("with a larger disk", ask(10*time.Hour, store.UsageQuery{}), 1, 20480+4096, 10*time.Hour)

	// By the hour, and in pages, with what ran in between.
	must(t, us.AddUsage(ctx, store.UsageSource{Name: "n1/x"}, []store.UsageTotal{total("s1", hour, 1000), total("s2", hour, 500)}, began))
	hours := ask(100*time.Hour, store.UsageQuery{Per: time.Hour, BySandbox: true, SandboxID: "s1"})
	if len(hours) < 100 || hours[0].ActiveMs != 1000 || hours[1].ActiveMs != 0 || hours[1].DiskMiBSec != 20480*3600 || !hours[1].Start.Equal(hour.Add(time.Hour)) {
		t.Fatalf("%d hours, first %+v", len(hours), hours[:min(3, len(hours))])
	}
	for _, q := range []store.UsageQuery{{}, {BySandbox: true}, {Per: 24 * time.Hour}, {Per: 24 * time.Hour, BySandbox: true}, {Per: time.Hour, Owner: "a"}} {
		whole := ask(50*time.Hour, q)
		var paged []store.UsageItem
		var sum int64
		for q.Limit = 3; ; {
			page := ask(50*time.Hour, q)
			if len(page) == 0 {
				break
			}
			paged = append(paged, page...)
			q.After = &page[len(page)-1]
		}
		if !slices.Equal(paged, whole) {
			t.Fatalf("%+v\n%+v\nin pages %+v", q, whole, paged)
		}
		for _, it := range whole {
			sum += it.DiskMiBSec
		}
		q.Per, q.BySandbox, q.After, q.Limit = 0, false, nil, 0
		var all int64
		for _, it := range ask(50*time.Hour, q) {
			all += it.DiskMiBSec
		}
		if sum > all || sum < all-int64(len(whole)) {
			t.Fatalf("%+v: %d in parts, %d in all", q, sum, all)
		}
	}

	// Lost and back.
	if ok, err := st.MarkSandboxLost(ctx, "s2", "gone"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	is("one lost", ask(10*time.Hour, store.UsageQuery{BySandbox: true}), 2, 4096, 0)
	must(t, st.UpdateSandbox(ctx, b))
	is("back", ask(10*time.Hour, store.UsageQuery{BySandbox: true}), 2, 4096, 10*time.Hour)

	// The end, after which later questions have the same answer.
	for _, id := range []string{"s1", "s2", "s3"} {
		must(t, st.DeleteSandbox(ctx, id))
	}
	end := ask(100*time.Hour, store.UsageQuery{})
	is("deleted", end, 0, 10240, 0)
	if later := ask(150*time.Hour, store.UsageQuery{}); !slices.Equal(later, end) {
		t.Fatalf("%+v, and later %+v", end, later)
	}
	if l := ask(100*time.Hour, store.UsageQuery{From: hour.Add(2 * time.Hour), To: hour.Add(9 * time.Hour)}); len(l) != 0 {
		t.Fatalf("after the end: %+v", l)
	}

	// One that never started, and one whose size nobody knows yet.
	broken, unknown := ownedSandbox("s4", "c"), ownedSandbox("s5", "d")
	broken.State, unknown.DiskMiB = "creating", 0
	must(t, st.CreateSandbox(ctx, broken))
	must(t, st.CreateSandbox(ctx, unknown))
	broken.State = "error"
	must(t, st.UpdateSandbox(ctx, broken))
	is("not started", append(ask(10*time.Hour, store.UsageQuery{Owner: "c"}), store.UsageItem{}), 0, 4096, 0)
	if l := ask(10*time.Hour, store.UsageQuery{Owner: "d"}); len(l) != 0 {
		t.Fatalf("a disk of nobody knows how much: %+v", l)
	}
	must(t, st.(store.OwnerStore).SetSandboxSize(ctx, "s5", 1, 512, 4096))
	is("known now", ask(10*time.Hour, store.UsageQuery{Owner: "d"}), 0, 4096, 10*time.Hour)
}

func testDiskUsagePruned(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, us := t.Context(), st.(store.UsageStore)
	ownersReady(t, st)
	for _, id := range []string{"s1", "s2"} {
		must(t, st.CreateSandbox(ctx, ownedSandbox(id, "a")))
	}
	time.Sleep(5 * time.Millisecond) // or it had no disk for any time
	must(t, st.DeleteSandbox(ctx, "s2"))
	now := time.Now().UTC()
	q := store.UsageQuery{From: now.Truncate(time.Hour), To: now.Truncate(time.Hour).Add(2 * time.Hour), BySandbox: true}
	want := sums(t, us, q)
	// What is not final stays, however short it should be kept.
	if _, err := st.(store.HistoryStore).PruneHistory(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := sums(t, us, q); len(got) != len(want) || len(got) != 2 {
		t.Fatalf("%+v, before %+v", got, want)
	}
}

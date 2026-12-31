package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func eventIDs(ds []store.Delivery) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, d.EventID)
	}
	return out
}

func testWebhooks(t *testing.T, st store.Store) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Millisecond)
	h1 := store.Webhook{ID: "wh1", OwnerID: "o", KeyID: "k", URL: "https://a.test/x", Events: "sandbox.created,sandbox.lost", Description: "d", Secret: "s1", CreatedAt: at, UpdatedAt: at}
	h2 := store.Webhook{ID: "wh2", OwnerID: "o", URL: "https://b.test", Secret: "s", CreatedAt: at.Add(time.Second), UpdatedAt: at}
	must(t, st.CreateWebhook(ctx, h2, 2))
	must(t, st.CreateWebhook(ctx, h1, 2))
	if err := st.CreateWebhook(ctx, store.Webhook{ID: "wh3", OwnerID: "o", CreatedAt: at, UpdatedAt: at}, 2); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("one too many: %v", err)
	}
	must(t, st.CreateWebhook(ctx, store.Webhook{ID: "wh4", OwnerID: "p", URL: "https://c.test", CreatedAt: at, UpdatedAt: at}, 2))
	if err := st.CreateWebhook(ctx, store.Webhook{ID: "wh4", OwnerID: "q", CreatedAt: at, UpdatedAt: at}, 2); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the same id: %v", err)
	}
	l, err := st.ListWebhooks(ctx, "o")
	must(t, err)
	if len(l) != 2 || l[0] != h1 || l[1].ID != "wh2" {
		t.Fatalf("list: %+v", l)
	}

	if l, err = st.ListWebhooks(ctx, ""); err != nil || len(l) != 3 {
		t.Fatalf("list of all: %+v %v", l, err)
	}

	h1.URL, h1.Events, h1.Description, h1.Disabled, h1.UpdatedAt = "https://a2.test", "", "e", true, at.Add(time.Minute)
	changed := h1
	changed.Secret, changed.OwnerID = "other", "other" // not what an update is for
	must(t, st.UpdateWebhook(ctx, changed))
	got, err := st.GetWebhook(ctx, "wh1")
	must(t, err)
	if got != h1 {
		t.Fatalf("after an update: %+v, want %+v", got, h1)
	}
	until := at.Add(24 * time.Hour)
	must(t, st.RotateWebhook(ctx, "wh1", "s2", until, at.Add(time.Hour)))
	got, err = st.GetWebhook(ctx, "wh1")
	must(t, err)
	if got.Secret != "s2" || got.PrevSecret != "s1" || got.PrevUntil == nil || !got.PrevUntil.Equal(until) || !got.UpdatedAt.Equal(at.Add(time.Hour)) || !got.Disabled {
		t.Fatalf("after a rotation: %+v", got)
	}
	must(t, st.DeleteWebhook(ctx, "wh1"))
	_, err = st.GetWebhook(ctx, "wh1")
	wantNotFound(t, err)
	wantNotFound(t, st.DeleteWebhook(ctx, "wh1"))
	wantNotFound(t, st.UpdateWebhook(ctx, h1))
	wantNotFound(t, st.RotateWebhook(ctx, "wh1", "s", until, at))
}

func testDeliveries(t *testing.T, st store.Store) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Millisecond)
	for _, id := range []string{"wh1", "wh2"} {
		must(t, st.CreateWebhook(ctx, store.Webhook{ID: id, OwnerID: "o", URL: "https://a.test", CreatedAt: at, UpdatedAt: at}, 9))
	}
	add := func(hook, event, order string, next time.Time) {
		t.Helper()
		must(t, st.AddDeliveries(ctx, []store.Delivery{{ID: hook + event, WebhookID: hook, EventID: event, EventType: "t", SandboxID: "sb", OrderKey: order, Payload: "{}", NextAttempt: next, CreatedAt: next}}))
	}
	due := func(now time.Time, want ...string) []store.Delivery {
		t.Helper()
		ds, err := st.DueDeliveries(ctx, now, 100, store.DueSkip{})
		must(t, err)
		if got := eventIDs(ds); !slices.Equal(got, append([]string{}, want...)) {
			t.Fatalf("due: %v, want %v", got, want)
		}
		return ds
	}
	must(t, st.AddDeliveries(ctx, nil))
	add("gone", "e1", "a", at)
	// Many at once, more than one statement has: what is told twice, before or in
	// the same call, and what is for a webhook that is gone stays out.
	must(t, st.CreateWebhook(ctx, store.Webhook{ID: "wh0", OwnerID: "o", URL: "https://a.test", CreatedAt: at, UpdatedAt: at}, 9))
	add("wh0", "m007", "a", at)
	many, want := []store.Delivery{}, []string{"m007"}
	for i := range 250 {
		ev := fmt.Sprintf("m%03d", i)
		for j, hook := range []string{"wh0", "gone", "wh0"} {
			many = append(many, store.Delivery{ID: fmt.Sprint(ev, j), WebhookID: hook, EventID: ev, EventType: "t", OrderKey: "a", Payload: "{}", NextAttempt: at, CreatedAt: at})
		}
		if i != 7 {
			want = append(want, ev)
		}
	}
	must(t, st.AddDeliveries(ctx, many))
	listed, err := st.ListDeliveries(ctx, "wh0", 0, 1000)
	must(t, err)
	slices.Reverse(listed)
	if ids := eventIDs(listed); !slices.Equal(ids, want) {
		t.Fatalf("many at once: %v, want %v", ids, want)
	}
	must(t, st.DeleteWebhook(ctx, "wh0"))
	add("wh1", "e1", "a", at)
	add("wh1", "e1", "a", at) // told twice
	add("wh1", "e2", "a", at)
	add("wh1", "e3", "b", at.Add(time.Second))
	add("wh2", "e2", "a", at.Add(2*time.Second))
	due(at.Add(-time.Second))
	due(at, "e1")
	first := due(at.Add(time.Minute), "e1", "e3", "e2")[0]
	if first.ID != "wh1e1" || first.State != store.DeliveryPending || first.Payload != "{}" || first.Attempts != 0 || first.DoneAt != nil || !first.CreatedAt.Equal(at) || first.SandboxID != "sb" {
		t.Fatalf("delivery: %+v", first)
	}

	// Leaving out a webhook, or all of an owner, makes room for the others.
	for _, c := range []struct {
		skip store.DueSkip
		want []string
	}{
		{store.DueSkip{Webhooks: []string{"wh1"}}, []string{"e2"}},
		{store.DueSkip{Webhooks: []string{"none", "wh2"}}, []string{"e1"}},
		{store.DueSkip{Webhooks: []string{"wh1", "wh2"}}, []string{}},
		{store.DueSkip{Owners: []string{"o"}}, []string{}},
		{store.DueSkip{Owners: []string{"none", "p"}, Webhooks: []string{"wh1"}}, []string{"e2"}},
	} {
		ds, err := st.DueDeliveries(ctx, at.Add(time.Minute), 1, c.skip)
		must(t, err)
		if got := eventIDs(ds); !slices.Equal(got, c.want) || len(ds) == 1 && ds[0].OwnerID != "o" {
			t.Fatalf("due without %v: %+v, want %v", c.skip, ds, c.want)
		}
	}

	// Only one gets it, and those behind it wait for its end.
	var won atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.ClaimDelivery(ctx, first, at.Add(30*time.Second))
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d claimed it", won.Load())
	}
	due(at.Add(10*time.Second), "e3", "e2") // e2 of wh2
	due(at.Add(time.Minute), "e3", "e2", "e1")

	late := first
	late.State = store.DeliveryDelivered
	must(t, st.FinishDelivery(ctx, late)) // of attempt 0: not the one that runs
	d, err := st.GetDelivery(ctx, "wh1", "wh1e1")
	must(t, err)
	if d.State != store.DeliveryPending || d.Attempts != 1 {
		t.Fatalf("after the end of another attempt: %+v", d)
	}
	d.NextAttempt, d.Status, d.Error = at.Add(time.Hour), 500, "http 500"
	must(t, st.FinishDelivery(ctx, d))
	due(at.Add(time.Minute), "e3", "e2")
	if err := st.RetryDelivery(ctx, "wh1", "wh1e1", at); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("retry of a pending one: %v", err)
	}
	d.State, d.Status, d.Error, d.DoneAt = store.DeliveryFailed, 404, "http 404", &at
	must(t, st.FinishDelivery(ctx, d))
	due(at.Add(time.Minute), "e2", "e3", "e2")
	got, err := st.GetDelivery(ctx, "wh1", "wh1e1")
	must(t, err)
	if got.State != store.DeliveryFailed || got.Status != 404 || got.Error != "http 404" || got.DoneAt == nil || !got.DoneAt.Equal(at) {
		t.Fatalf("failed: %+v", got)
	}
	must(t, st.RetryDelivery(ctx, "wh1", "wh1e1", at))
	due(at, "e1")
	_, err = st.GetDelivery(ctx, "wh2", "wh1e1")
	wantNotFound(t, err)
	wantNotFound(t, st.RetryDelivery(ctx, "wh2", "wh1e1", at))

	// Pages, the newest first.
	page, err := st.ListDeliveries(ctx, "wh1", 0, 2)
	must(t, err)
	if !slices.Equal(eventIDs(page), []string{"e3", "e2"}) {
		t.Fatalf("first page: %v", eventIDs(page))
	}
	page, err = st.ListDeliveries(ctx, "wh1", page[1].Seq, 2)
	must(t, err)
	if !slices.Equal(eventIDs(page), []string{"e1"}) {
		t.Fatalf("second page: %v", eventIDs(page))
	}

	must(t, st.UpdateWebhook(ctx, store.Webhook{ID: "wh1", URL: "https://a.test", Disabled: true, UpdatedAt: at}))
	due(at.Add(time.Minute), "e2") // of wh2

	n, err := st.PruneDeliveries(ctx, at.Add(time.Second))
	must(t, err)
	if n != 2 {
		t.Fatalf("pruned %d", n)
	}
	must(t, st.DeleteWebhook(ctx, "wh1"))
	page, err = st.ListDeliveries(ctx, "wh1", 0, 10)
	must(t, err)
	if len(page) != 0 {
		t.Fatalf("deliveries of a deleted webhook: %+v", page)
	}
	due(at.Add(time.Minute), "e2")
}

func testIdempotentCalls(t *testing.T, st store.Store) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Millisecond)
	call := func(token, print string, now time.Time) store.IdempotentCall {
		return store.IdempotentCall{ID: "c", Fingerprint: print, Token: token, LockedUntil: now.Add(time.Minute), ExpiresAt: now.Add(time.Hour)}
	}
	begin := func(token, print string, now time.Time, want bool) store.IdempotentCall {
		t.Helper()
		got, ok, err := st.BeginCall(ctx, call(token, print, now), now)
		must(t, err)
		if ok != want {
			t.Fatalf("begin by %s: %v %+v", token, ok, got)
		}
		return got
	}

	var won atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := call(fmt.Sprint(i), "f", at)
			c.ID = "race"
			if _, ok, err := st.BeginCall(ctx, c, at); err != nil {
				t.Error(err)
			} else if ok {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d began the same call", won.Load())
	}

	begin("t1", "f", at, true)
	begin("t1", "f", at, true) // whoever did not hear that it began asks again
	if old := begin("t2", "f", at, false); old.Token != "t1" || old.Status != 0 || old.Fingerprint != "f" {
		t.Fatalf("running: %+v", old)
	}
	must(t, st.RenewCall(ctx, "c", "t1", at.Add(2*time.Minute)))
	begin("t2", "f", at.Add(90*time.Second), false)
	begin("t2", "g", at.Add(3*time.Minute), false) // given up, but another request
	begin("t2", "f", at.Add(3*time.Minute), true)
	wantNotFound(t, st.RenewCall(ctx, "c", "t1", at.Add(time.Hour)))
	wantNotFound(t, st.FinishCall(ctx, "c", "t1", 200, "x", at.Add(time.Hour)))
	wantNotFound(t, st.DropCall(ctx, "c", "t1"))
	must(t, st.FinishCall(ctx, "c", "t2", 201, `{"id":"é"}`, at.Add(2*time.Hour)))
	wantNotFound(t, st.DropCall(ctx, "c", "t2"))
	if old := begin("t3", "f", at.Add(90*time.Minute), false); old.Status != 201 || old.Body != `{"id":"é"}` || !old.ExpiresAt.Equal(at.Add(2*time.Hour)) {
		t.Fatalf("finished: %+v", old)
	}
	begin("t3", "g", at.Add(2*time.Hour), true)
	must(t, st.DropCall(ctx, "c", "t3"))
	begin("t4", "h", at, true)
	n, err := st.PruneCalls(ctx, at.Add(time.Hour))
	must(t, err)
	if n != 2 {
		t.Fatalf("pruned %d", n)
	}
	begin("t5", "f", at, true)
}

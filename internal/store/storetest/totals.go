package storetest

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testTotals(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	all, ok := st.(store.Totaler)
	if !ok {
		t.Fatal("the store has no Totals")
	}
	has := func(want store.Totals) {
		t.Helper()
		got, err := all.Totals(ctx)
		must(t, err)
		if !maps.Equal(got.Sandboxes, want.Sandboxes) || got.Queued != want.Queued || got.Deliveries != want.Deliveries || !got.FirstDue.Equal(want.FirstDue) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
	has(store.Totals{})

	at := time.Now().UTC().Truncate(time.Millisecond)
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k", CreatedAt: at}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n", LastHeartbeat: at}))
	for id, state := range map[string]string{"a": "running", "b": "running", "c": "hibernated", "d": "lost", "gone": "running"} {
		must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o" + id, TemplateID: "base", Runtime: "local", NodeID: "n", State: state, CreatedAt: at}))
	}
	must(t, st.DeleteSandbox(ctx, "gone"))
	must(t, st.CreateWebhook(ctx, store.Webhook{ID: "wh", OwnerID: "o", URL: "https://x", CreatedAt: at, UpdatedAt: at}, 10))
	var ds []store.Delivery
	for i, id := range []string{"d1", "d2", "d3"} {
		ds = append(ds, store.Delivery{ID: id, WebhookID: "wh", EventID: id, EventType: "t", OrderKey: id, Payload: "{}", NextAttempt: at.Add(time.Duration(i) * time.Minute), CreatedAt: at})
	}
	must(t, st.AddDeliveries(ctx, ds))
	first, err := st.GetDelivery(ctx, "wh", "d1")
	must(t, err)
	first.State, first.DoneAt = store.DeliveryDelivered, &at
	must(t, st.FinishDelivery(ctx, first))
	waits, err := st.EnqueueSandbox(ctx, waiting("w", "oa", "", at.Add(time.Hour)), store.Quota{Owner: 1})
	must(t, err)
	if !waits {
		t.Fatal("it does not wait")
	}
	has(store.Totals{Queued: 1, Sandboxes: map[string]int{"running": 2, "hibernated": 1, "lost": 1}, Deliveries: 2, FirstDue: at.Add(time.Minute)})
}

package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// testSameAnswers holds the cases where the memory store once answered
// differently from SQL (found by FuzzStoresAgree).
func testSameAnswers(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	base := us(time.Now())

	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o", Hash: "h1"}))
	wantConflict(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o", Hash: "h2"}))

	must(t, st.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "base"}))
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "base", VCPUs: 2}))
	wantConflict(t, st.UpsertTemplate(ctx, store.Template{ID: "t2", Name: "base"}))

	for _, id := range []string{"sb3", "sb1", "sb4", "sb2"} {
		must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o", TemplateID: "t1", Runtime: "local", State: "running", CreatedAt: base}))
	}
	list, err := st.ListSandboxes(ctx, "o")
	must(t, err)
	var order string
	for _, sb := range list {
		order += sb.ID + " "
	}
	if order != "sb1 sb2 sb3 sb4 " {
		t.Fatalf("sandboxes created at the same time come as %s", order)
	}

	// The routes of a replica that left do not come back with it.
	rs, nr := st.(store.ReplicaStore), st.(store.NodeRouteStore)
	r := store.Replica{ID: "r1", InternalAddr: "a", StartedAt: base, HeartbeatAt: base}
	for _, leave := range []func(){
		func() { must(t, rs.DeleteReplica(ctx, "r1")) },
		func() {
			must(t, rs.RegisterReplica(ctx, store.Replica{ID: "r2", InternalAddr: "b", StartedAt: base, HeartbeatAt: base.Add(time.Minute)}, base.Add(time.Second)))
		},
	} {
		must(t, rs.RegisterReplica(ctx, r, base))
		must(t, nr.ReplaceNodeRoutes(ctx, "r1", map[string]int{"n1": 1}, base))
		leave()
		must(t, rs.RegisterReplica(ctx, r, base))
		routes, err := nr.ListNodeRoutes(ctx, "n1", "", base, base)
		must(t, err)
		if len(routes) != 0 {
			t.Fatalf("routes of a replica that left: %+v", routes)
		}
	}
}

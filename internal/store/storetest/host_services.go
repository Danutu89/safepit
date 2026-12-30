package storetest

import (
	"reflect"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func testHostServices(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	var last int64
	is := func(changed bool, want ...proto.HostService) {
		t.Helper()
		got, rev, err := st.ListHostServices(ctx)
		must(t, err)
		if got == nil || len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
		if changed != (rev > last) || rev < last {
			t.Errorf("the number went from %d to %d", last, rev)
		}
		last = rev
	}
	is(false)
	at := us(time.Now().Add(-time.Hour))
	my := proto.HostService{Name: "mysql", Socket: "/run/my.sock", Owners: []string{"o1", "o2"}, MaxConnections: 9, MaxConnectionsPerOwner: 3, UpdatedAt: at}
	got, isNew, err := st.PutHostService(ctx, my)
	must(t, err)
	my.CreatedAt = at
	if !isNew || !reflect.DeepEqual(got, my) {
		t.Errorf("new: %v %+v", isNew, got)
	}
	is(true, my)
	cache := proto.HostService{Name: "cache", Socket: "/run/c.sock", Owners: []string{}, UpdatedAt: at, CreatedAt: at}
	_, _, err = st.PutHostService(ctx, cache)
	must(t, err)
	is(true, cache, my)
	my.Socket, my.Owners, my.MaxConnections, my.UpdatedAt = "/run/2.sock", []string{"*"}, 8, at.Add(time.Minute)
	got, isNew, err = st.PutHostService(ctx, my)
	must(t, err)
	if isNew || !reflect.DeepEqual(got, my) {
		t.Errorf("replaced: %v %+v", isNew, got)
	}
	is(true, cache, my)
	wantNotFound(t, st.DeleteHostService(ctx, "nope"))
	is(false, cache, my)
	must(t, st.DeleteHostService(ctx, "cache"))
	is(true, my)

	// The services of a sandbox are set once.
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
	sb := store.Sandbox{ID: "s1", OwnerID: "o1", TemplateID: "base", Runtime: "local", State: "running", Services: `[{"name":"mysql"}]`}
	must(t, st.CreateSandbox(ctx, sb))
	sb.Services = ""
	must(t, st.UpdateSandbox(ctx, sb))
	if sb, err := st.GetSandbox(ctx, "s1"); err != nil || sb.Services != `[{"name":"mysql"}]` {
		t.Errorf("%q, %v", sb.Services, err)
	}
}

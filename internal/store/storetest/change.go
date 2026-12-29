package storetest

import (
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testChangeSandbox(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	sb := ownedSandbox("s1", "o1")
	sb.Name = "Login page"
	must(t, st.CreateSandbox(ctx, sb))
	check := func(name string, end *time.Time) {
		t.Helper()
		got, err := st.GetSandbox(ctx, "s1")
		must(t, err)
		if got.Name != name || (got.ExpiresAt == nil) != (end == nil) || end != nil && !got.ExpiresAt.Equal(*end) {
			t.Fatalf("%q until %v, want %q until %v", got.Name, got.ExpiresAt, name, end)
		}
	}
	check("Login page", nil)

	soon, later := now.Add(time.Hour), now.Add(24*time.Hour)
	must(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Expires: true, ExpiresAt: &soon}))
	check("Login page", &soon)
	name := "Pagina de login ✓"
	must(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Name: &name}))
	check(name, &soon)
	// Another change was read before this one, and is written after it.
	sb.State = "paused"
	must(t, st.UpdateSandbox(ctx, sb))
	check(name, &soon)
	list, err := st.ListSandboxes(ctx, "o1")
	must(t, err)
	if len(list) != 1 || list[0].Name != name {
		t.Fatalf("listed as %+v", list)
	}
	none := ""
	must(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Name: &none, Expires: true, ExpiresAt: &later}))
	check("", &later)
	must(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Expires: true}))
	check("", nil)

	// One whose time is over is deleted at any moment.
	past := now.Add(-time.Minute)
	must(t, st.SetSandboxExpiry(ctx, "s1", &past))
	wantNotFound(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Name: &name, Expires: true, ExpiresAt: &later}))
	check("", &past)
	must(t, st.SetSandboxExpiry(ctx, "s1", nil))
	sb.State = "error"
	must(t, st.UpdateSandbox(ctx, sb))
	wantNotFound(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Name: &name}))
	must(t, st.DeleteSandbox(ctx, "s1"))
	wantNotFound(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Name: &name}))
	wantNotFound(t, st.ChangeSandbox(ctx, "none", store.SandboxChange{Name: &name}))
}

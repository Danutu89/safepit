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

func testTouchAPIKey(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o1", Hash: "h1", CreatedAt: now}))
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k2", OwnerID: "o1", Hash: "h2", CreatedAt: now}))
	check := func(client string, at time.Time) {
		t.Helper()
		k, err := st.LookupAPIKey(ctx, "h1")
		must(t, err)
		if k.LastClient != client || k.LastUsedAt == nil || !k.LastUsedAt.Equal(at) {
			t.Fatalf("%q at %v, want %q at %v", k.LastClient, k.LastUsedAt, client, at)
		}
	}
	if k, err := st.LookupAPIKey(ctx, "h1"); err != nil || k.LastUsedAt != nil || k.LastClient != "" {
		t.Fatalf("%+v %v", k, err)
	}
	must(t, st.TouchAPIKey(ctx, "k1", "one", now, now.Add(-time.Minute)))
	check("one", now)
	// Another replica read the key before that.
	must(t, st.TouchAPIKey(ctx, "k1", "two", now.Add(time.Second), now.Add(-59*time.Second)))
	check("one", now)
	name := "renamed"
	_, err := st.UpdateAPIKey(ctx, "k1", &name, nil)
	must(t, err)
	check("one", now)
	later := now.Add(time.Minute)
	must(t, st.TouchAPIKey(ctx, "k1", "three", later, now))
	check("three", later)
	if k, err := st.GetAPIKey(ctx, "k2"); err != nil || k.LastUsedAt != nil {
		t.Fatalf("another key: %+v %v", k, err)
	}
	must(t, st.TouchAPIKey(ctx, "none", "x", later, now))
}

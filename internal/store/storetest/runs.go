package storetest

import (
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testSandboxRun(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st)
	must(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm1", Hash: "ah", CreatedAt: now}))
	soon, later := now.Add(time.Minute), now.Add(time.Hour)
	check := func(id, run, reason string, end *time.Time) {
		t.Helper()
		sb, err := st.GetSandbox(ctx, id)
		must(t, err)
		if sb.Run != run || sb.EndReason != reason || (sb.ExpiresAt == nil) != (end == nil) || end != nil && !sb.ExpiresAt.Equal(*end) {
			t.Fatalf("%s: %q, %q until %v; want %q, %q until %v", id, sb.Run, sb.EndReason, sb.ExpiresAt, run, reason, end)
		}
	}
	sb := ownedSandbox("s1", "o1")
	sb.State = "creating"
	must(t, st.CreateSandbox(ctx, sb))
	check("s1", "", "", nil)
	must(t, st.SetSandboxRun(ctx, "s1", store.RunChange{To: "running"}))
	// Who read it before that writes it back.
	sb.State = "running"
	must(t, st.UpdateSandbox(ctx, sb))
	check("s1", "running", "", nil)

	exited := store.Event{ID: "e1", Type: "sandbox.exited", OwnerID: "o1", SandboxID: "s1", At: now, Data: "{}"}
	wantNotFound(t, st.SetSandboxRun(ctx, "s1", store.RunChange{From: "other", To: "exited", End: &soon, Events: []store.Event{exited}}))
	check("s1", "running", "", nil)
	must(t, st.SetSandboxRun(ctx, "s1", store.RunChange{From: "running", To: "exited", End: &soon, Events: []store.Event{exited}}))
	check("s1", "exited", store.EndExited, &soon)
	// Another replica was told as well.
	again := exited
	again.ID = "e2"
	wantNotFound(t, st.SetSandboxRun(ctx, "s1", store.RunChange{From: "running", To: "exited", End: &later, Events: []store.Event{again}}))
	check("s1", "exited", store.EndExited, &soon)
	if es, ok := st.(store.EventStore); ok {
		p, err := es.ListEvents(ctx, store.EventQuery{After: -1, Limit: 10})
		must(t, err)
		if len(p.Events) != 1 || p.Events[0].ID != "e1" {
			t.Fatalf("events: %+v", p.Events)
		}
	}

	// From here on it is there because somebody wants it.
	must(t, st.ChangeSandbox(ctx, "s1", store.SandboxChange{Expires: true, ExpiresAt: &later}))
	check("s1", "exited", "", &later)

	// An end that comes earlier stays, with its reason.
	sb = ownedSandbox("s2", "o1")
	sb.ExpiresAt, sb.Run = &soon, "running"
	must(t, st.CreateSandbox(ctx, sb))
	must(t, st.SetSandboxRun(ctx, "s2", store.RunChange{From: "running", To: "exited", End: &later}))
	check("s2", "exited", "", &soon)
	sb = ownedSandbox("s3", "o1")
	sb.ExpiresAt, sb.Run = &later, "running"
	must(t, st.CreateSandbox(ctx, sb))
	must(t, st.SetSandboxRun(ctx, "s3", store.RunChange{From: "running", To: "exited", End: &soon}))
	check("s3", "exited", store.EndExited, &soon)

	must(t, st.DeleteSandbox(ctx, "s3"))
	wantNotFound(t, st.SetSandboxRun(ctx, "s3", store.RunChange{From: "exited", To: "running"}))
	wantNotFound(t, st.SetSandboxRun(ctx, "none", store.RunChange{To: "running"}))
}

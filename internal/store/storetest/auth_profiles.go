package storetest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testAuthProfiles(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	at := us(time.Now().Add(-time.Hour))
	must(t, st.PutAuthProfile(ctx, store.AuthProfile{OwnerID: "o", Agent: "codex", Blob: "one", UpdatedAt: at}))
	must(t, st.PutAuthProfile(ctx, store.AuthProfile{OwnerID: "o", Agent: "claude", Blob: "c", UpdatedAt: at}))
	must(t, st.PutAuthProfile(ctx, store.AuthProfile{OwnerID: "other", Agent: "codex", Blob: "theirs", UpdatedAt: at}))

	get := func(owner, agent string) store.AuthProfile {
		t.Helper()
		p, err := st.GetAuthProfile(ctx, owner, agent)
		must(t, err)
		return p
	}
	if p := get("o", "codex"); p != (store.AuthProfile{OwnerID: "o", Agent: "codex", Blob: "one", CreatedAt: at, UpdatedAt: at}) {
		t.Errorf("profile = %+v", p)
	}
	_, err := st.GetAuthProfile(ctx, "o", "agy")
	wantNotFound(t, err)
	l, err := st.ListAuthProfiles(ctx, "o")
	must(t, err)
	if len(l) != 2 || l[0].Agent != "claude" || l[1].Agent != "codex" || l[0].Blob != "" || l[1].Blob != "" {
		t.Errorf("list = %+v; want claude and codex, without their blobs", l)
	}
	if l, err = st.ListAuthProfiles(ctx, "nobody"); err != nil || l == nil || len(l) != 0 {
		t.Errorf("list of nobody = %#v, %v", l, err)
	}

	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
	for _, id := range []string{"a", "b", "c"} {
		must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o", TemplateID: "base", Runtime: "local", State: "running", AgentAuth: "codex"}))
	}
	// Written once: an update of the record does not change it.
	sb, err := st.GetSandbox(ctx, "a")
	must(t, err)
	if sb.AgentAuth != "codex" {
		t.Errorf("agent auth = %q", sb.AgentAuth)
	}
	sb.AgentAuth = ""
	must(t, st.UpdateSandbox(ctx, sb))
	if sb, err = st.GetSandbox(ctx, "a"); err != nil || sb.AgentAuth != "codex" {
		t.Errorf("agent auth after an update = %q, %v", sb.AgentAuth, err)
	}

	// One sandbox at a time.
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i, id := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = st.AcquireAuthLease(ctx, "o", "codex", id)
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, store.ErrConflict) {
			t.Errorf("acquire: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d sandboxes got the lease; want one", won)
	}
	has := get("o", "codex").LeaseSandboxID
	must(t, st.AcquireAuthLease(ctx, "o", "codex", has)) // again, by the one that has it
	wantNotFound(t, st.AcquireAuthLease(ctx, "o", "agy", has))
	wantConflict(t, st.DeleteAuthProfile(ctx, "o", "codex", false))
	later := at.Add(time.Minute)
	wantConflict(t, st.ReplaceAuthBlob(ctx, "o", "codex", "zero", "stolen", later))
	wantNotFound(t, st.ReplaceAuthBlob(ctx, "o", "agy", "one", "stolen", later))
	must(t, st.ReplaceAuthBlob(ctx, "o", "codex", "one", "two", later))
	if p := get("o", "codex"); p.Blob != "two" || p.LeaseSandboxID != has || !p.UpdatedAt.Equal(later) || !p.CreatedAt.Equal(at) {
		t.Errorf("after the change: %+v", p)
	}

	// The lease of a sandbox that is gone, or lost, holds nobody up.
	rest := slices.DeleteFunc([]string{"a", "b", "c"}, func(id string) bool { return id == has })
	must(t, st.DeleteSandbox(ctx, has))
	must(t, st.AcquireAuthLease(ctx, "o", "codex", rest[0]))
	if ok, err := st.MarkSandboxLost(ctx, rest[0], ""); err != nil || !ok {
		t.Fatalf("lost: %v %v", ok, err)
	}
	must(t, st.AcquireAuthLease(ctx, "o", "codex", rest[1]))

	// A new login: what the sandbox has of the old one is not written back.
	must(t, st.PutAuthProfile(ctx, store.AuthProfile{OwnerID: "o", Agent: "codex", Blob: "three"}))
	wantConflict(t, st.ReplaceAuthBlob(ctx, "o", "codex", "two", "two again", later))
	if p := get("o", "codex"); p.Blob != "three" || p.LeaseSandboxID != "" {
		t.Errorf("after a new login: %+v", p)
	}
	must(t, st.AcquireAuthLease(ctx, "o", "codex", rest[1]))
	must(t, st.DeleteAuthProfile(ctx, "o", "codex", true))
	wantNotFound(t, st.DeleteAuthProfile(ctx, "o", "codex", false))
	if p := get("other", "codex"); p.Blob != "theirs" {
		t.Errorf("the profile of another owner: %+v", p)
	}
}

package storetest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// A template is made once, and goes only when nothing needs it.
func testOwnTemplates(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	ownersReady(t, st) // the template t1
	own := store.Template{ID: "php-8.3", Name: "php-8.3", VCPUs: 2, MemoryMiB: 1024, DiskMiB: 8192, Description: "PHP 8.3; it's own", CreatedAt: now}
	must(t, st.CreateTemplate(ctx, own))
	wantConflict(t, st.CreateTemplate(ctx, store.Template{ID: "php-8.3", Name: "other"}))
	wantConflict(t, st.CreateTemplate(ctx, store.Template{ID: "other", Name: "php-8.3"}))
	got, err := st.GetTemplate(ctx, "php-8.3")
	must(t, err)
	if !got.CreatedAt.Equal(now) {
		t.Fatalf("created at %v, want %v", got.CreatedAt, now)
	}
	if got.CreatedAt = now; got != own {
		t.Fatalf("got %+v, want %+v", got, own)
	}

	inUse := func(what string, want store.TemplateInUseError) {
		t.Helper()
		var use *store.TemplateInUseError
		if err := st.DeleteTemplate(ctx, "php-8.3"); !errors.As(err, &use) || *use != want {
			t.Fatalf("%s: %v, want %+v", what, err, want)
		}
		if _, err := st.GetTemplate(ctx, "php-8.3"); err != nil {
			t.Fatalf("%s: the template went away: %v", what, err)
		}
	}
	sb := store.Sandbox{ID: "s1", OwnerID: "o", TemplateID: "php-8.3", Runtime: "local", State: "lost"}
	must(t, st.CreateSandbox(ctx, sb))
	inUse("a sandbox", store.TemplateInUseError{Sandboxes: 1})
	must(t, st.DeleteSandbox(ctx, "s1"))

	sn := store.Snapshot{ID: "sn1", OwnerID: "o", Name: "a", Runtime: "local", TemplateID: "php-8.3", State: "creating", CreatedAt: now}
	must(t, st.CreateSnapshot(ctx, sn, 0))
	inUse("a snapshot", store.TemplateInUseError{Snapshots: 1})
	sn.State = "error"
	must(t, st.FinishSnapshot(ctx, sn))

	for _, owner := range []string{"a", "b"} {
		_, err = st.SetOwner(ctx, owner, store.OwnerChange{Default: &store.OwnerDefault{Template: "php-8.3"}})
		must(t, err)
	}
	inUse("defaults", store.TemplateInUseError{Owners: 2})
	for _, owner := range []string{"a", "b"} {
		_, err = st.SetOwner(ctx, owner, store.OwnerChange{Default: &store.OwnerDefault{}})
		must(t, err)
	}

	// One that waits for the place of another.
	q := store.Quota{Owner: 1}
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: "s2", OwnerID: "q", TemplateID: "t1", Runtime: "local", State: "running"}))
	w := waiting("w1", "q", "k", now.Add(time.Hour))
	w.Sandbox.TemplateID = "php-8.3"
	if queued, err := st.EnqueueSandbox(ctx, w, q); err != nil || !queued {
		t.Fatalf("queued: %v, %v", queued, err)
	}
	inUse("a queued sandbox", store.TemplateInUseError{Sandboxes: 1})
	must(t, st.EndQueued(ctx, "w1", ""))

	// What ended and what failed don't hold it, and no sandbox comes after it.
	must(t, st.DeleteTemplate(ctx, "php-8.3"))
	wantNotFound(t, st.DeleteTemplate(ctx, "php-8.3"))
	sb.ID = "s3"
	if err := st.CreateSandbox(ctx, sb); !errors.Is(err, store.ErrTemplateGone) {
		t.Fatalf("a sandbox of a template that is gone: %v", err)
	}
	if qs, ok := st.(store.SandboxQuotaStore); ok {
		if err := qs.CreateSandboxWithQuota(ctx, sb, store.Quota{}); !errors.Is(err, store.ErrTemplateGone) {
			t.Fatalf("within a quota: %v", err)
		}
	}
	if _, err := st.SetOwner(ctx, "a", store.OwnerChange{Default: &store.OwnerDefault{Template: "php-8.3"}}); !errors.Is(err, store.ErrTemplateGone) {
		t.Fatalf("a default that is gone: %v", err)
	}
	if o, err := st.GetOwner(ctx, "a"); err != nil || o.DefaultTemplate != "" {
		t.Fatalf("the default is %q, %v", o.DefaultTemplate, err)
	}
	image := store.Snapshot{ID: "sn2", OwnerID: "o", Name: "b", Runtime: "local", TemplateID: "php-8.3", Image: "alpine", State: "creating"}
	if err := st.CreateSnapshot(ctx, image, 0); !errors.Is(err, store.ErrTemplateGone) {
		t.Fatalf("an image with the agent of a template that is gone: %v", err)
	}
	must(t, st.CreateTemplate(ctx, own))
	must(t, st.CreateSandbox(ctx, sb))
	must(t, st.CreateSnapshot(ctx, image, 0))
}

// Creates race with the removal: the template goes, or it has sandboxes.
func testOwnTemplatesConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	for i := range 20 {
		id := fmt.Sprint("t", i)
		must(t, st.CreateTemplate(ctx, store.Template{ID: id, Name: id}))
		var wg sync.WaitGroup
		var made, removed error
		wg.Add(2)
		go func() {
			defer wg.Done()
			made = st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o", TemplateID: id, Runtime: "local", State: "creating"})
		}()
		go func() { defer wg.Done(); removed = st.DeleteTemplate(ctx, id) }()
		wg.Wait()
		_, err := st.GetTemplate(ctx, id)
		if errors.As(removed, new(*store.TemplateInUseError)) && made == nil && err == nil ||
			removed == nil && errors.Is(made, store.ErrTemplateGone) && errors.Is(err, store.ErrNotFound) {
			continue
		}
		t.Fatalf("create: %v, remove: %v, the template: %v", made, removed, err)
	}
}

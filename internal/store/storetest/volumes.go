package storetest

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testVolumes(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	at := us(time.Now().Add(-time.Hour))
	vol := func(id, owner, name string, after time.Duration) store.Volume {
		return store.Volume{ID: id, OwnerID: owner, Name: name, APIKeyID: "k", NodeID: "n1", SizeMiB: 1024, State: "creating", CreatedAt: at.Add(after)}
	}
	same := func(got, want store.Volume) {
		t.Helper()
		if time.Since(got.UpdatedAt) > time.Minute {
			t.Errorf("updated at %v", got.UpdatedAt)
		}
		got.UpdatedAt = time.Time{}
		if got != want {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	}
	inUse := func(err error) {
		t.Helper()
		if !errors.Is(err, store.ErrVolumeInUse) {
			t.Fatalf("got %v, want ErrVolumeInUse", err)
		}
	}
	a, b, other := vol("vol-a", "o1", "a", time.Second), vol("vol-b", "o1", "b", 0), vol("vol-c", "o2", "a", 0)
	for _, v := range []store.Volume{a, b, other} {
		must(t, st.CreateVolume(ctx, v, 2))
	}
	wantConflict(t, st.CreateVolume(ctx, vol("vol-d", "o1", "a", 0), 0))
	wantConflict(t, st.CreateVolume(ctx, vol("vol-a", "o3", "x", 0), 0))
	if err := st.CreateVolume(ctx, vol("vol-d", "o1", "d", 0), 2); !errors.Is(err, store.ErrTooManyVolumes) {
		t.Fatalf("a third of two: %v", err)
	}
	for ref, want := range map[string]store.Volume{"a": a, "vol-a": a, "b": b} {
		got, err := st.GetVolume(ctx, "o1", ref)
		must(t, err)
		same(got, want)
	}
	for _, ref := range []string{"", "vol-c", "c"} {
		_, err := st.GetVolume(ctx, "o1", ref)
		wantNotFound(t, err)
	}
	// An id wins over a name that looks like it.
	must(t, st.CreateVolume(ctx, vol("vol-e", "o1", "vol-a", 0), 0))
	got, err := st.GetVolume(ctx, "o1", "vol-a")
	must(t, err)
	same(got, a)
	must(t, st.DeleteVolume(ctx, "vol-e"))
	wantNotFound(t, st.DeleteVolume(ctx, "vol-e"))

	ids := func(owner string) string {
		t.Helper()
		l, err := st.ListVolumes(ctx, owner)
		must(t, err)
		if l == nil {
			t.Fatal("a nil list")
		}
		var out []string
		for _, v := range l {
			out = append(out, v.ID)
		}
		return strings.Join(out, " ")
	}
	if ids("o1") != "vol-b vol-a" || ids("") != "vol-b vol-c vol-a" || ids("o9") != "" {
		t.Fatalf("lists: %q, %q, %q", ids("o1"), ids(""), ids("o9"))
	}

	// Only a ready one can be used, and only by one live sandbox.
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o1", TemplateID: "base", State: "running", Volumes: `[{"volume":"vol-a"}]`}))
	}
	if sb, err := st.GetSandbox(ctx, "sb1"); err != nil || sb.Volumes != `[{"volume":"vol-a"}]` {
		t.Fatalf("%+v, %v", sb, err)
	}
	must(t, st.UpdateSandbox(ctx, store.Sandbox{ID: "sb1", OwnerID: "o1", TemplateID: "base", State: "running"}))
	if sb, err := st.GetSandbox(ctx, "sb1"); err != nil || sb.Volumes == "" {
		t.Fatalf("an update lost the volumes: %+v, %v", sb, err)
	}
	wantNotFound(t, st.AcquireVolume(ctx, "vol-a", "sb1"))
	must(t, st.SetVolumeState(ctx, "vol-a", "creating", "ready"))
	wantNotFound(t, st.SetVolumeState(ctx, "vol-a", "creating", "ready"))
	must(t, st.AcquireVolume(ctx, "vol-a", "sb1"))
	must(t, st.AcquireVolume(ctx, "vol-a", "sb1")) // again: it has it
	inUse(st.AcquireVolume(ctx, "vol-a", "sb2"))
	inUse(st.SetVolumeState(ctx, "vol-a", "ready", "deleting"))
	inUse(st.ResizeVolume(ctx, "vol-a", 2048))
	a.State, a.SandboxID = "ready", "sb1"
	got, err = st.GetVolume(ctx, "o1", "a")
	must(t, err)
	same(got, a)

	// A sandbox that is gone or lost has nothing.
	must(t, st.DeleteSandbox(ctx, "sb1"))
	a.SandboxID = ""
	got, err = st.GetVolume(ctx, "o1", "a")
	must(t, err)
	same(got, a)
	must(t, st.AcquireVolume(ctx, "vol-a", "sb2"))
	if ok, err := st.MarkSandboxLost(ctx, "sb2", "gone"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	must(t, st.ResizeVolume(ctx, "vol-a", 2048))
	a.SizeMiB = 2048
	got, err = st.GetVolume(ctx, "o1", "a")
	must(t, err)
	same(got, a)

	// Of many at once one gets it.
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: "sb4", OwnerID: "o1", TemplateID: "base", State: "running"}))
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = st.AcquireVolume(ctx, "vol-a", []string{"sb3", "sb4"}[i%2])
		}()
	}
	wg.Wait()
	got, err = st.GetVolume(ctx, "o1", "a")
	must(t, err)
	for i, err := range errs {
		if mine := got.SandboxID == []string{"sb3", "sb4"}[i%2]; mine != (err == nil) || !mine && !errors.Is(err, store.ErrVolumeInUse) {
			t.Fatalf("%s has it, and %d got %v", got.SandboxID, i, err)
		}
	}
	must(t, st.DeleteSandbox(ctx, got.SandboxID))
	must(t, st.SetVolumeState(ctx, "vol-a", "ready", "deleting"))
	wantNotFound(t, st.AcquireVolume(ctx, "vol-a", "sb2"))
	wantNotFound(t, st.ResizeVolume(ctx, "vol-a", 4096))
	must(t, st.DeleteVolume(ctx, "vol-a"))

	// They count at their full size for the storage of an owner, but don't keep
	// them from having sandboxes.
	limit := 1024 + 512
	_, err = st.SetOwner(ctx, "o1", store.OwnerChange{Limits: &store.OwnerLimits{MaxStorageMiB: &limit}})
	must(t, err)
	over := func(err error, asked int64) {
		t.Helper()
		var le *store.LimitError
		if !errors.As(err, &le) || le.Name != store.LimitStorage || le.Asked != asked || le.Used != 1024 {
			t.Fatalf("got %v (%+v)", err, le)
		}
	}
	over(st.CreateVolume(ctx, vol("vol-f", "o1", "f", 0), 0), 1024)
	must(t, st.SetVolumeState(ctx, "vol-b", "creating", "ready"))
	over(st.ResizeVolume(ctx, "vol-b", 2048), 1024)
	must(t, st.ResizeVolume(ctx, "vol-b", limit))
	u, err := st.UseOfOwner(ctx, "o1")
	must(t, err)
	if u.VolumeBytes != int64(limit)<<20 || u.SnapshotBytes != 0 {
		t.Fatalf("%+v", u)
	}
	must(t, st.(store.SandboxQuotaStore).CreateSandboxWithQuota(ctx, store.Sandbox{ID: "sb5", OwnerID: "o1", TemplateID: "base", State: "creating"}, store.Quota{}))
	_, err = st.SuspendOwner(ctx, "o3", "late", time.Now())
	must(t, err)
	if err := st.CreateVolume(ctx, vol("vol-g", "o3", "g", 0), 0); !errors.As(err, new(*store.SuspendedError)) {
		t.Fatalf("a suspended owner: %v", err)
	}
}

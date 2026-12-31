package storetest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func testAdminTokens(t *testing.T, st store.Store) {
	ctx, now := t.Context(), us(time.Now())
	must(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_1", Name: "ops", Hash: "h1", Prefix: "spa_1", CreatedAt: now}))
	wantConflict(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_1", Hash: "other"}))
	wantConflict(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_2", Hash: "h1"}))

	got, err := st.LookupAdminToken(ctx, "h1", now)
	must(t, err)
	if got.ID != "adm_1" || got.Name != "ops" || got.Prefix != "spa_1" || !got.CreatedAt.Equal(now) || got.LastUsedAt != nil {
		t.Fatalf("%+v", got)
	}
	// Neither table answers for the other.
	_, err = st.LookupAPIKey(ctx, "h1")
	wantNotFound(t, err)
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "key_1", OwnerID: "o", Hash: "k1", Prefix: "sp_"}))
	_, err = st.LookupAdminToken(ctx, "k1", now)
	wantNotFound(t, err)
	// A token that was never rotated has an empty hash before it.
	_, err = st.LookupAdminToken(ctx, "", now)
	wantNotFound(t, err)

	must(t, st.RotateAdminToken(ctx, "adm_1", "h2", "spa_2", now.Add(time.Hour)))
	for hash, until := range map[string]time.Time{"h1": now.Add(59 * time.Minute), "h2": now.Add(100 * time.Hour)} {
		if got, err := st.LookupAdminToken(ctx, hash, until); err != nil || got.ID != "adm_1" || got.Prefix != "spa_2" {
			t.Fatalf("%s: %+v, %v", hash, got, err)
		}
	}
	_, err = st.LookupAdminToken(ctx, "h1", now.Add(time.Hour))
	wantNotFound(t, err)

	must(t, st.TouchAdminToken(ctx, "adm_1", now))
	must(t, st.RevokeAdminToken(ctx, "adm_1", now))
	must(t, st.RevokeAdminToken(ctx, "adm_1", now.Add(time.Hour)))
	for _, hash := range []string{"h1", "h2"} {
		_, err = st.LookupAdminToken(ctx, hash, now)
		wantNotFound(t, err)
	}
	got, err = st.GetAdminToken(ctx, "adm_1")
	must(t, err)
	if got.RevokedAt == nil || !got.RevokedAt.Equal(now) || got.LastUsedAt == nil || !got.LastUsedAt.Equal(now) {
		t.Fatalf("%+v", got)
	}
	wantNotFound(t, st.RotateAdminToken(ctx, "adm_1", "h3", "spa_3", now))
	wantNotFound(t, st.RevokeAdminToken(ctx, "none", now))
	_, err = st.GetAdminToken(ctx, "none")
	wantNotFound(t, err)

	must(t, st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_0", Hash: "h0", CreatedAt: now.Add(time.Second)}))
	l, err := st.ListAdminTokens(ctx)
	must(t, err)
	if len(l) != 2 || l[0].ID != "adm_1" || l[1].ID != "adm_0" {
		t.Fatalf("%+v", l)
	}
}

func testUpdateAPIKey(t *testing.T, st store.Store) {
	ctx := t.Context()
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k", OwnerID: "o", Name: "a", Hash: "h", Prefix: "sp_", Policy: "p"}))
	name, policy, none := "b", "q", ""
	for _, c := range []struct {
		name, policy         *string
		wantName, wantPolicy string
	}{{nil, nil, "a", "p"}, {&name, nil, "b", "p"}, {nil, &policy, "b", "q"}, {&none, &none, "", ""}} {
		k, err := st.UpdateAPIKey(ctx, "k", c.name, c.policy)
		must(t, err)
		if stored, err := st.GetAPIKey(ctx, "k"); err != nil || stored != k || k.Name != c.wantName || k.Policy != c.wantPolicy || k.Hash != "h" {
			t.Fatalf("%+v, %+v, %v", k, stored, err)
		}
	}
	_, err := st.UpdateAPIKey(ctx, "none", &name, nil)
	wantNotFound(t, err)
	must(t, st.RevokeAPIKey(ctx, "k", time.Now()))
	_, err = st.UpdateAPIKey(ctx, "k", &name, nil)
	wantConflict(t, err)
}

func testSecretVersions(t *testing.T, st store.Store) {
	ctx := t.Context()
	write := func(value string, want *int64) (store.Secret, error) {
		return st.WriteSecret(ctx, store.Secret{OwnerID: "o", Name: "s", Domain: "x.org", Header: "X", Value: value}, want)
	}
	v := func(n int64) *int64 { return &n }
	_, err := write("a", v(1))
	wantConflict(t, err)
	first, err := write("a", v(0))
	must(t, err)
	if first.Version != 1 || first.CreatedAt.IsZero() {
		t.Fatalf("%+v", first)
	}
	_, err = write("b", v(0))
	wantConflict(t, err)
	must(t, st.PutSecret(ctx, store.Secret{OwnerID: "o", Name: "s", Domain: "x.org", Header: "X", Value: "c", UpdatedAt: first.UpdatedAt.Add(time.Hour)}))
	_, err = write("d", v(1))
	wantConflict(t, err)

	// Of many that saw the same version, one writes.
	var wrote atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := write("e", v(2)); err == nil {
				wrote.Add(1)
			} else if !errors.Is(err, store.ErrConflict) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	l, err := st.ListSecrets(ctx, "o")
	must(t, err)
	if wrote.Load() != 1 || len(l) != 1 || l[0].Version != 3 || l[0].Value != "e" || !us(l[0].CreatedAt).Equal(us(first.CreatedAt)) {
		t.Fatalf("%d wrote: %+v", wrote.Load(), l)
	}
}

func testCordon(t *testing.T, st store.Store) {
	ctx := t.Context()
	n := store.Node{ID: "n", URL: "http://n", Runtime: "local", TokenHash: "h", State: "ready", LastHeartbeat: us(time.Now())}
	must(t, st.UpsertNode(ctx, n))
	must(t, st.SetNodeCordoned(ctx, "n", true))
	wantNotFound(t, st.SetNodeCordoned(ctx, "none", true))
	check := func(want bool) {
		t.Helper()
		got, err := st.GetNode(ctx, "n")
		must(t, err)
		if got.Cordoned != want {
			t.Fatalf("cordoned %v, want %v", got.Cordoned, want)
		}
	}
	// A registration and a heartbeat write the row without knowing of it.
	must(t, st.UpsertNode(ctx, n))
	check(true)
	if ns, ok := st.(interface {
		UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error)
	}); ok {
		if wrote, err := ns.UpsertNodeIfNotRevoked(ctx, n, n); err != nil || !wrote {
			t.Fatal(wrote, err)
		}
		check(true)
	}
	must(t, st.SetNodeCordoned(ctx, "n", false))

	// Sleep only changes from what it was, and no other write touches it.
	swap := func(id, old, sleep string, want bool) {
		t.Helper()
		if ok, err := st.SwapNodeSleep(ctx, id, old, sleep); err != nil || ok != want {
			t.Fatalf("%s from %q to %q: %v %v, want %v", id, old, sleep, ok, err, want)
		}
	}
	swap("n", "", "a", true)
	swap("n", "", "b", false)
	swap("none", "", "a", false)
	n, err := st.GetNode(ctx, "n")
	must(t, err)
	must(t, st.SetNodeLabels(ctx, "n", proto.NodeLabels{"kind": "vm"}))
	n.Labels = proto.NodeLabels{"kind": "metal"} // each of them by its own rule
	n.Sleep, n.Built = "of an old read", "2027-02-01T00:00:00Z"
	must(t, st.UpsertNode(ctx, n))
	if n, err = st.GetNode(ctx, "n"); err != nil || n.Sleep != "a" || n.Built != "2027-02-01T00:00:00Z" || n.Labels["kind"] != "vm" {
		t.Fatalf("%q %q %v %v", n.Sleep, n.Built, n.Labels, err)
	}
	swap("n", "a", "", true)
	check(false)
}

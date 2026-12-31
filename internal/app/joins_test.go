package app

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// TestResolveHAJoinTokenConcurrentAndExpiry: two replicas resolving at the
// same time on one SQLite file agree on a single token; once it expires a
// new one replaces it.
func TestResolveHAJoinTokenConcurrentAndExpiry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := dir + "/safepit.db"
	a, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const clusterKey = "cluster-secret-test"
	const ttl = time.Hour
	var wg sync.WaitGroup
	results := make([]joinTokenResolution, 2)
	errs := make([]error, 2)
	for i, st := range []store.Store{a, b} {
		wg.Add(1)
		go func(i int, st store.Store) {
			defer wg.Done()
			results[i], errs[i] = resolveHAJoinToken(ctx, st, st.(store.SettingsStore), clusterKey, "", "", ttl)
		}(i, st)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("resolve %d: %v", i, err)
		}
	}
	if results[0].AppToken == "" || results[0].AppToken != results[1].AppToken {
		t.Fatalf("concurrent replicas disagreed: %q vs %q", results[0].AppToken, results[1].AppToken)
	}
	if results[0].GatewayToken != "" || results[1].GatewayToken != "" {
		t.Fatal("auto join token must be validated through join_tokens (no static gateway token)")
	}
	first := results[0].AppToken
	// Both replicas see it used; the token is valid before expiry.
	if _, err := a.ConsumeJoinToken(ctx, store.HashKey(first), time.Now().UTC()); err != nil {
		t.Fatalf("consume current token: %v", err)
	}
	// After expiry the next resolve creates and installs a new token.
	expireJoinToken(t, path, first)
	next, err := resolveHAJoinToken(ctx, b, b, clusterKey, "", "", ttl)
	if err != nil {
		t.Fatal(err)
	}
	if next.AppToken == "" || next.AppToken == first {
		t.Fatalf("expired join token not replaced: old=%q new=%q", first, next.AppToken)
	}
	if _, err := a.ConsumeJoinToken(ctx, store.HashKey(first), time.Now().UTC()); err == nil {
		t.Fatal("expired join token still accepted")
	}
	if _, err := a.ConsumeJoinToken(ctx, store.HashKey(next.AppToken), time.Now().UTC()); err != nil {
		t.Fatalf("replacement join token rejected: %v", err)
	}
	// Another replica now reads the replacement from the shared setting.
	again, err := resolveHAJoinToken(ctx, a, a, clusterKey, "", "", ttl)
	if err != nil || again.AppToken != next.AppToken {
		t.Fatalf("replica did not reuse replacement: %q %v", again.AppToken, err)
	}
}

// expireJoinToken moves the end of tok into the past, in the database itself.
func expireJoinToken(t *testing.T, path, tok string) {
	t.Helper()
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec("UPDATE join_tokens SET expires_at = ? WHERE token_hash = ?",
		time.Now().Add(-time.Minute).UnixNano(), store.HashKey(tok))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("expired %d tokens, %v; want 1", n, err)
	}
}

// slowReplica is a replica that stops for a while right after it has put its
// join token in the shared setting, or right before it does.
type slowReplica struct {
	*store.SQL
	before, after func()
}

func (r *slowReplica) swap(do func() (bool, error)) (bool, error) {
	if r.before != nil {
		r.before()
	}
	ok, err := do()
	if ok && err == nil && r.after != nil {
		r.after()
	}
	return ok, err
}

func (r *slowReplica) SetSettingIfAbsent(ctx context.Context, key, value string) (bool, error) {
	return r.swap(func() (bool, error) { return r.SQL.SetSettingIfAbsent(ctx, key, value) })
}

func (r *slowReplica) SwapSetting(ctx context.Context, key, old, value string) (bool, error) {
	return r.swap(func() (bool, error) { return r.SQL.SwapSetting(ctx, key, old, value) })
}

// A replica that installs its token, then stops while the token ends and
// another replica installs a newer one, must leave the newer one alone when it
// goes on. That holds both when the other replica has already installed its
// token and when it has only created it.
func TestLateReplicaKeepsTheNewerJoinToken(t *testing.T) {
	const clusterKey = "cluster-secret-test"
	for _, installed := range []bool{true, false} {
		name := "installed"
		if !installed {
			name = "only created"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := t.TempDir() + "/safepit.db"
			open := func() *store.SQL {
				st, err := store.OpenSQLite(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				return st
			}
			late, other := &slowReplica{SQL: open()}, &slowReplica{SQL: open()}
			resolve := func(r *slowReplica) (string, error) {
				got, err := resolveHAJoinToken(ctx, r, r, clusterKey, "", "", time.Hour)
				return got.AppToken, err
			}

			created, goOn, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var newer string
			var newerErr error
			late.after = func() {
				list, err := late.ListJoinTokens(ctx)
				if err != nil || len(list) != 1 {
					t.Errorf("tokens after the first install: %v, %v", list, err)
				}
				for _, tok := range list {
					if err := late.RevokeJoinToken(ctx, tok.ID, time.Now()); err != nil {
						t.Error(err)
					}
				}
				if !installed {
					other.before = func() { close(created); <-goOn }
				}
				go func() {
					defer close(done)
					newer, newerErr = resolve(other)
				}()
				if installed {
					<-done
				} else {
					<-created
				}
			}
			if _, err := resolve(late); err != nil {
				t.Fatal(err)
			}
			close(goOn)
			<-done
			if newerErr != nil {
				t.Fatal(newerErr)
			}
			if _, err := other.ConsumeJoinToken(ctx, store.HashKey(newer), time.Now()); err != nil {
				t.Fatalf("the token in use was revoked by a replica with an older one: %v", err)
			}
		})
	}
}

// Installing a new token still ends the older automatic ones, and only those.
func TestNewJoinTokenRevokesTheOlderAutomaticOnes(t *testing.T) {
	ctx := t.Context()
	for _, ha := range []bool{false, true} {
		st := store.NewMemory()
		old, _, err := createAutoJoinToken(ctx, st, "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJoinToken(ctx, store.JoinToken{ID: "jt_operator", TokenHash: store.HashKey("operator"), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		var got joinTokenResolution
		if ha {
			got, err = resolveHAJoinToken(ctx, st, st, "cluster-secret-test", "", "", time.Hour)
		} else {
			got, err = resolveNonHAJoinToken(ctx, st, "", "", time.Hour)
		}
		if err != nil {
			t.Fatal(err)
		}
		for tok, want := range map[string]bool{old: false, "operator": true, got.AppToken: true} {
			_, err := st.ConsumeJoinToken(ctx, store.HashKey(tok), time.Now())
			if (err == nil) != want {
				t.Errorf("ha=%v: token accepted %v, want %v (%v)", ha, err == nil, want, err)
			}
		}
	}
}

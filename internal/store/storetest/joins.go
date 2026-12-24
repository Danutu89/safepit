package storetest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testJoinTokens(t *testing.T, st store.Store) {
	defer st.Close()
	js, ok := st.(store.JoinTokenStore)
	if !ok {
		t.Fatalf("%T does not implement JoinTokenStore", st)
	}
	ctx := context.Background()
	base := us(time.Now())
	exp := base.Add(time.Hour)
	tok := store.JoinToken{
		ID: "jt_1", TokenHash: store.HashKey("spj_one"), CreatedAt: base,
		ExpiresAt: &exp, MaxUses: 2,
	}
	must(t, js.CreateJoinToken(ctx, tok))
	wantConflict(t, js.CreateJoinToken(ctx, tok))
	wantConflict(t, js.CreateJoinToken(ctx, store.JoinToken{ID: "jt_dup_hash", TokenHash: tok.TokenHash, CreatedAt: base}))

	got, err := js.GetJoinToken(ctx, "jt_1")
	must(t, err)
	if got.ID != tok.ID || got.TokenHash != tok.TokenHash || !got.CreatedAt.Equal(base) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || got.MaxUses != 2 || got.Uses != 0 || got.RevokedAt != nil {
		t.Fatalf("join token = %+v, want %+v", got, tok)
	}
	byHash, err := js.GetJoinTokenByHash(ctx, tok.TokenHash)
	must(t, err)
	if byHash.ID != tok.ID {
		t.Fatalf("by hash = %+v", byHash)
	}
	if _, err := js.GetJoinToken(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing join token: %v", err)
	}
	if _, err := js.GetJoinTokenByHash(ctx, store.HashKey("missing")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing join token hash: %v", err)
	}

	// Consuming a use increments atomically and enforces max_uses.
	c1, err := js.ConsumeJoinToken(ctx, tok.TokenHash, base)
	must(t, err)
	if c1.Uses != 1 {
		t.Fatalf("uses after first consume = %d, want 1", c1.Uses)
	}
	c2, err := js.ConsumeJoinToken(ctx, tok.TokenHash, base)
	must(t, err)
	if c2.Uses != 2 {
		t.Fatalf("uses after second consume = %d, want 2", c2.Uses)
	}
	if _, err := js.ConsumeJoinToken(ctx, tok.TokenHash, base); !errors.Is(err, store.ErrJoinTokenInvalid) {
		t.Fatalf("consume over max_uses: %v", err)
	}
	if _, err := js.ConsumeJoinToken(ctx, store.HashKey("unknown"), base); !errors.Is(err, store.ErrJoinTokenInvalid) {
		t.Fatalf("consume unknown hash: %v", err)
	}

	// Expiry: valid before, invalid at/after expires_at.
	exp2 := base.Add(time.Minute)
	must(t, js.CreateJoinToken(ctx, store.JoinToken{ID: "jt_exp", TokenHash: store.HashKey("spj_exp"), CreatedAt: base, ExpiresAt: &exp2}))
	if _, err := js.ConsumeJoinToken(ctx, store.HashKey("spj_exp"), exp2.Add(-time.Second)); err != nil {
		t.Fatalf("consume before expiry: %v", err)
	}
	if _, err := js.ConsumeJoinToken(ctx, store.HashKey("spj_exp"), exp2); !errors.Is(err, store.ErrJoinTokenInvalid) {
		t.Fatalf("consume at expiry: %v", err)
	}

	// No expiry, unlimited uses (0/0).
	must(t, js.CreateJoinToken(ctx, store.JoinToken{ID: "jt_forever", TokenHash: store.HashKey("spj_forever"), CreatedAt: base}))
	for i := 0; i < 3; i++ {
		if _, err := js.ConsumeJoinToken(ctx, store.HashKey("spj_forever"), base); err != nil {
			t.Fatalf("consume unlimited #%d: %v", i, err)
		}
	}

	// Revocation.
	revAt := base.Add(2 * time.Minute)
	must(t, js.RevokeJoinToken(ctx, "jt_exp", revAt))
	gotExp, err := js.GetJoinToken(ctx, "jt_exp")
	must(t, err)
	if gotExp.RevokedAt == nil || !gotExp.RevokedAt.Equal(revAt) {
		t.Fatalf("revoked_at = %v, want %v", gotExp.RevokedAt, revAt)
	}
	if _, err := js.ConsumeJoinToken(ctx, store.HashKey("spj_exp"), base); !errors.Is(err, store.ErrJoinTokenInvalid) {
		t.Fatalf("consume revoked token: %v", err)
	}
	if err := js.RevokeJoinToken(ctx, "missing", revAt); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoke missing: %v", err)
	}

	// Concurrent consumption of a limited token is atomic: exactly max uses
	// succeed (also with two processes on one SQLite file).
	must(t, js.CreateJoinToken(ctx, store.JoinToken{ID: "jt_race", TokenHash: store.HashKey("spj_race"), CreatedAt: base, MaxUses: 5}))
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := js.ConsumeJoinToken(ctx, store.HashKey("spj_race"), base); err == nil {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 5 {
		t.Fatalf("concurrent consumes = %d, want 5", successes.Load())
	}
	raceTok, err := js.GetJoinToken(ctx, "jt_race")
	must(t, err)
	if raceTok.Uses != 5 {
		t.Fatalf("uses after race = %d, want 5", raceTok.Uses)
	}

	list, err := js.ListJoinTokens(ctx)
	must(t, err)
	if len(list) != 4 {
		t.Fatalf("list join tokens: %d entries", len(list))
	}
}

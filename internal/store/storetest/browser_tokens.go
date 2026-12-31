package storetest

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testBrowserTokens(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	soon, late := now.Add(30*time.Second), now.Add(time.Hour)
	add := func(hash, owner, person string, expires time.Time) store.BrowserToken {
		t.Helper()
		b := store.BrowserToken{Hash: hash, OwnerID: owner, Person: person, SandboxID: "s1", Action: "read_file", Path: "/a b", AdminID: "adm_1", ExpiresAt: expires}
		must(t, st.AddBrowserToken(ctx, b))
		return b
	}
	live := func(at time.Time, want ...string) {
		t.Helper()
		got, err := st.LiveBrowserTokens(ctx, []string{"h1", "h2", "h3", "h4", "nope"}, at)
		must(t, err)
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Fatalf("live: %v, want %v", got, want)
		}
	}
	use := func(hash string, at time.Time) error {
		_, err := st.UseBrowserToken(ctx, hash, at, late)
		return err
	}
	h1 := add("h1", "o1", "ann", soon)
	add("h2", "o1", "ann", soon)
	add("h3", "o1", "bob", soon)
	add("h4", "o2", "ann", soon)
	if st.AddBrowserToken(ctx, h1) == nil {
		t.Fatal("the same token twice")
	}

	// Once, and only before it expires.
	wantNotFound(t, use("nope", now))
	wantNotFound(t, use("h1", soon))
	got, err := st.UseBrowserToken(ctx, "h1", now, late)
	must(t, err)
	if h1.ExpiresAt = late; got != h1 {
		t.Fatalf("got %+v, want %+v", got, h1)
	}
	wantNotFound(t, use("h1", now))

	// What it opened lives longer than the others.
	live(now, "h1", "h2", "h3", "h4")
	live(soon, "h1")
	live(late)
	if none, err := st.LiveBrowserTokens(ctx, nil, now); err != nil || len(none) != 0 {
		t.Fatalf("live of none: %v %v", none, err)
	}

	// A person is out of one owner, with what they have open.
	must(t, st.DeleteBrowserTokensOf(ctx, "o1", "ann"))
	must(t, st.DeleteBrowserTokensOf(ctx, "o1", "ann"))
	live(now, "h3", "h4")
	wantNotFound(t, use("h2", now))

	must(t, st.DeleteBrowserToken(ctx, "h3"))
	must(t, st.DeleteBrowserToken(ctx, "h3"))
	live(now, "h4")
	must(t, st.PruneBrowserTokens(ctx, soon.Add(-time.Second)))
	live(now, "h4")
	must(t, st.PruneBrowserTokens(ctx, soon))
	live(now)

	// More than fit in one query.
	many := make([]string, 1201)
	for i := range many {
		many[i] = "none"
	}
	add("last", "o1", "ann", soon)
	if got, err := st.LiveBrowserTokens(ctx, append(many, "last"), now); err != nil || !slices.Equal(got, []string{"last"}) {
		t.Fatalf("live of many: %v %v", got, err)
	}
}

// Whoever comes at the same time, one gets it.
func testBrowserTokensConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	for _, hash := range []string{"a", "b", "c"} {
		must(t, st.AddBrowserToken(ctx, store.BrowserToken{Hash: hash, OwnerID: "o", Person: "p", SandboxID: "s", Action: "terminal", AdminID: "adm_1", ExpiresAt: now.Add(time.Hour)}))
		var wg sync.WaitGroup
		errs := make([]error, 12)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = st.UseBrowserToken(ctx, hash, now, now.Add(time.Hour))
			}()
		}
		wg.Wait()
		got := 0
		for _, err := range errs {
			if err == nil {
				got++
				continue
			}
			wantNotFound(t, err)
		}
		if got != 1 {
			t.Fatalf("%d got the token", got)
		}
	}
}

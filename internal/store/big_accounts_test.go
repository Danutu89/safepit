package store_test

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// onBoth runs f with an empty store of each dialect that is there.
func onBoth(t *testing.T, f func(t *testing.T, s *store.SQL)) {
	t.Run("sqlite", func(t *testing.T) {
		s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		f(t, s)
	})
	t.Run("postgres", func(t *testing.T) {
		s, err := store.OpenPostgres(postgresSchema(t))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		f(t, s)
	})
}

// Names whose order depends on who sorts them.
func ownerNames(n int) (l []string) {
	for i := range n {
		l = append(l, []string{"o", "O", "o-", "o.", "ö", "z"}[i%6]+fmt.Sprint(i/6))
	}
	return l
}

// The pages of the owners are those of the memory store, which sorts all of
// them each time.
func TestOwnerPagesOfAnySize(t *testing.T) {
	onBoth(t, func(t *testing.T, s *store.SQL) {
		ctx, mem := t.Context(), store.NewMemory()
		must(t, s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
		rng := rand.New(rand.NewSource(1))
		names := ownerNames(90)
		at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
		for i, o := range names {
			kind := rng.Intn(8) // bit 0: a key, 1: a row, 2: sandboxes
			for _, st := range []store.Store{mem, s} {
				if kind&1 != 0 {
					must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k" + o, OwnerID: o, Hash: "h" + o, CreatedAt: at.Add(time.Duration(i) * time.Second)}))
				}
				if kind&2 != 0 {
					if _, err := st.(store.OwnerStore).SuspendOwner(ctx, o, "why", at); err != nil {
						t.Fatal(err)
					}
					if i%3 != 0 {
						if _, err := st.(store.OwnerStore).ResumeOwner(ctx, o, at); err != nil {
							t.Fatal(err)
						}
					}
				}
				for j := range (kind >> 2) * 3 {
					id := fmt.Sprint(o, "/", j)
					must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: o, TemplateID: "base", State: "running", CreatedAt: at.Add(time.Duration(i-j) * time.Second)}))
					if j > 0 || i%2 == 0 {
						must(t, st.DeleteSandbox(ctx, id))
					}
				}
			}
		}
		yes, no := true, false
		for _, suspended := range []*bool{nil, &yes, &no} {
			for _, limit := range []int{1, 2, 7, 31, 1000} {
				page := store.OwnerPage{Limit: limit, Suspended: suspended}
				for seen := 0; ; {
					want, err := mem.ListOwners(ctx, page)
					must(t, err)
					got, err := s.ListOwners(ctx, page)
					must(t, err)
					if g, w := ownersText(got), ownersText(want); g != w {
						t.Fatalf("%d after %q:\n%swant\n%s", limit, page.After, g, w)
					}
					if seen += len(got); len(got) < limit {
						if seen < 10 {
							t.Fatalf("only %d owners", seen)
						}
						break
					}
					page.After = got[limit-1].ID
				}
			}
		}
	})
}

func ownersText(l []store.Owner) (s string) {
	for _, o := range l {
		s += fmt.Sprintln(o.ID, o.Suspension != nil)
	}
	return s
}

// The pages of the usage are those of the memory store, whatever the period,
// the size of the page and what it is split by.
func TestUsagePagesOfAnySize(t *testing.T) {
	onBoth(t, func(t *testing.T, s *store.SQL) {
		ctx, mem := t.Context(), store.NewMemory()
		must(t, s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
		rng := rand.New(rand.NewSource(2))
		end := time.Now().UTC().Truncate(24 * time.Hour)
		var ids []string
		for i, o := range ownerNames(24) {
			for j := range 1 + i%4 {
				id := fmt.Sprint(o, "/", j)
				ids = append(ids, id)
				for _, st := range []store.Store{mem, s} {
					must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: o, TemplateID: "base", State: "running", CreatedAt: end}))
				}
			}
		}
		for h := range 24 * 4 {
			at := end.Add(-time.Duration(h) * time.Hour)
			var l []store.UsageTotal
			for _, id := range ids {
				switch rng.Intn(20) {
				case 0: // nothing used is not an item
					l = append(l, store.UsageTotal{SandboxID: id, Hour: at, VCPUs: 1, MemoryMiB: 512})
				case 1, 2:
					l = append(l, store.UsageTotal{SandboxID: id, Hour: at, VCPUs: 1 + rng.Intn(2), MemoryMiB: 512, Used: store.Used{ActiveMs: rng.Int63n(9000), BytesIn: rng.Int63n(3)}})
				}
			}
			for _, st := range []store.UsageStore{mem, s} {
				must(t, st.AddUsage(ctx, store.UsageSource{Name: "n"}, l, at.Add(30*time.Minute)))
			}
		}
		for _, hours := range []int{1, 23, 24, 72, 24 * 9} {
			for _, q := range []store.UsageQuery{
				{}, {BySandbox: true}, {Per: time.Hour}, {Per: 24 * time.Hour}, {BySandbox: true, Per: time.Hour}, {BySandbox: true, Per: 24 * time.Hour},
				{Owner: "o1", BySandbox: true}, {SandboxID: "O1/0", Per: time.Hour},
			} {
				q.From, q.To = end.Add(-time.Duration(hours+20)*time.Hour), end.Add(-20*time.Hour)
				for _, q.Limit = range []int{2, 50, 5000} {
					if q.Limit == 2 && q.Per == time.Hour {
						continue // a page for each hour of each sandbox: slow, and nothing new
					}
					for q.After = nil; ; {
						want, err := mem.SumUsage(ctx, q)
						must(t, err)
						got, err := s.SumUsage(ctx, q)
						must(t, err)
						if !slices.Equal(got, want) {
							t.Fatalf("%+v:\n%+v\nwant\n%+v", q, got, want)
						}
						if len(got) < q.Limit {
							break
						}
						q.After = &got[q.Limit-1]
					}
				}
			}
		}
	})
}

// What is asked about an account with many sandboxes at each create, and a page
// of a server with many accounts, answer from an index as far as they go.
func TestReadsOfBigAccountsUseAnIndex(t *testing.T) {
	s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const use = "SEARCH sandboxes USING COVERING INDEX sandboxes_owner_use (owner_id=?)"
	for read, c := range map[string]struct {
		want string
		n    int
		not  string
	}{
		"count": {use, 1, ""},
		"use":   {use, 2, ""},
		"live":  {use, 1, ""},
		// Each part is a query of its own, which ends with the page.
		"owners":        {"SCAN (subquery-", 3, ""},
		"owners active": {"SCAN (subquery-", 3, ""},
		"suspended":     {"USING INDEX owners_suspended (id>?)", 1, ""},
		// The hours of the owners of the page, in the period.
		"usage":      {"SEARCH usage_hours USING INDEX usage_hours_owner (owner_id=? AND hour>? AND hour<?)", 1, "usage_hours_hour"},
		"usage next": {"SEARCH usage_hours USING INDEX usage_hours_owner (owner_id=? AND hour>? AND hour<?)", 1, "usage_hours_hour"},
		"disks":      {"SEARCH disk_spans USING INDEX sqlite_autoindex_disk_spans_1 ((owner_id,sandbox_id)>(?,?))", 1, "TEMP B-TREE"},
		// And a key's sandboxes stay in order.
		"key": {"sandboxes_owner_created (owner_id=?)", 1, "TEMP B-TREE"},
	} {
		plan, err := store.PlanOfAccount(t.Context(), s, read)
		must(t, err)
		if n := strings.Count(plan, c.want); n != c.n || c.not != "" && strings.Contains(plan, c.not) {
			t.Errorf("%s:\n%swant %d of %q, and no %q", read, plan, c.n, c.want, c.not)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

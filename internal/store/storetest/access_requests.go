package storetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func accessSandbox(t *testing.T, st store.Store, id, owner string) {
	t.Helper()
	ctx := context.Background()
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "t1"}))
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: owner, APIKeyID: "k", TemplateID: "t1", Runtime: "local", State: "running"}))
}

func accessIDs(t *testing.T, st store.Store, q store.AccessRequestQuery) string {
	t.Helper()
	l, err := st.ListAccessRequests(context.Background(), q)
	must(t, err)
	if l == nil {
		t.Fatal("a nil list")
	}
	var out []string
	for _, ar := range l {
		out = append(out, ar.ID)
	}
	return strings.Join(out, " ")
}

func testAccessRequests(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	accessSandbox(t, st, "sb1", "o1")
	accessSandbox(t, st, "sb2", "o1")
	accessSandbox(t, st, "sb3", "o2")
	at := us(time.Now().Add(-time.Hour))
	req := func(id, sb, owner string, after time.Duration, hosts ...string) store.AccessRequest {
		return store.AccessRequest{ID: id, OwnerID: owner, SandboxID: sb, Hosts: hosts, Reason: "pip install", State: "pending", CreatedAt: at.Add(after)}
	}
	a := req("ar-a", "sb1", "o1", 0, "files.pythonhosted.org", "pypi.org")
	got, made, err := st.CreateAccessRequest(ctx, a, 2)
	must(t, err)
	if !made || got.ID != "ar-a" || fmt.Sprint(got.Hosts) != "[files.pythonhosted.org pypi.org]" {
		t.Fatalf("made %v %+v", made, got)
	}
	// The same hosts again, while it is pending: the one there is.
	got, made, err = st.CreateAccessRequest(ctx, req("ar-x", "sb1", "o1", time.Second, "files.pythonhosted.org", "pypi.org"), 2)
	must(t, err)
	if made || got.ID != "ar-a" || got.Reason != "pip install" || !got.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("again: made %v %+v", made, got)
	}
	b := req("ar-b", "sb1", "o1", 2*time.Second, "pypi.org")
	_, made, err = st.CreateAccessRequest(ctx, b, 2)
	must(t, err)
	if !made {
		t.Fatal("other hosts are another request")
	}
	if _, _, err := st.CreateAccessRequest(ctx, req("ar-c", "sb1", "o1", 3*time.Second, "x.org"), 2); !errors.Is(err, store.ErrTooManyAccessRequests) {
		t.Fatalf("a third pending of two: %v", err)
	}
	for _, sb := range []string{"nope", "sb3"} { // missing, or another owner's
		if _, _, err := st.CreateAccessRequest(ctx, req("ar-z", sb, "o1", 0, "x.org"), 0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("on %s: %v", sb, err)
		}
	}
	_, _, err = st.CreateAccessRequest(ctx, req("ar-d", "sb2", "o1", time.Second, "x.org"), 0)
	must(t, err)
	_, _, err = st.CreateAccessRequest(ctx, req("ar-e", "sb3", "o2", 0, "x.org"), 0)
	must(t, err)

	ar, err := st.GetAccessRequest(ctx, "ar-b")
	must(t, err)
	if ar.OwnerID != "o1" || ar.SandboxID != "sb1" || ar.State != "pending" || ar.DecidedAt != nil || !ar.CreatedAt.Equal(b.CreatedAt) {
		t.Fatalf("got %+v", ar)
	}
	_, err = st.GetAccessRequest(ctx, "ar-zz")
	wantNotFound(t, err)

	if got := accessIDs(t, st, store.AccessRequestQuery{OwnerID: "o1"}); got != "ar-a ar-d ar-b" {
		t.Fatalf("o1: %q", got)
	}
	if got := accessIDs(t, st, store.AccessRequestQuery{OwnerID: "o1", SandboxID: "sb1"}); got != "ar-a ar-b" {
		t.Fatalf("sb1: %q", got)
	}
	if got := accessIDs(t, st, store.AccessRequestQuery{OwnerID: "o1", SandboxID: "sb3"}); got != "" {
		t.Fatalf("another owner's sandbox: %q", got)
	}

	decided := us(time.Now())
	must(t, st.DecideAccessRequest(ctx, "ar-a", "approved", decided))
	wantConflict(t, st.DecideAccessRequest(ctx, "ar-a", "denied", decided))
	wantNotFound(t, st.DecideAccessRequest(ctx, "ar-zz", "denied", decided))
	ar, err = st.GetAccessRequest(ctx, "ar-a")
	must(t, err)
	if ar.State != "approved" || ar.DecidedAt == nil || !ar.DecidedAt.Equal(decided) {
		t.Fatalf("decided: %+v", ar)
	}
	if got := accessIDs(t, st, store.AccessRequestQuery{OwnerID: "o1", State: "pending"}); got != "ar-d ar-b" {
		t.Fatalf("pending: %q", got)
	}
	if got := accessIDs(t, st, store.AccessRequestQuery{OwnerID: "o1", State: "approved"}); got != "ar-a" {
		t.Fatalf("approved: %q", got)
	}
	// Decided, it no longer counts, nor is it given back for the same hosts.
	got, made, err = st.CreateAccessRequest(ctx, req("ar-f", "sb1", "o1", 4*time.Second, "files.pythonhosted.org", "pypi.org"), 2)
	must(t, err)
	if !made || got.ID != "ar-f" {
		t.Fatalf("after a decision: made %v %+v", made, got)
	}

	// They go with their sandbox.
	must(t, st.DeleteSandbox(ctx, "sb1"))
	if got := accessIDs(t, st, store.AccessRequestQuery{OwnerID: "o1"}); got != "ar-d" {
		t.Fatalf("after the sandbox: %q", got)
	}
	_, err = st.GetAccessRequest(ctx, "ar-b")
	wantNotFound(t, err)
	if _, _, err := st.CreateAccessRequest(ctx, req("ar-g", "sb1", "o1", 0, "x.org"), 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("on a destroyed sandbox: %v", err)
	}
}

// The limit holds for requests made at once, and the same hosts asked at once
// give one request.
func testAccessRequestsConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	accessSandbox(t, st, "sb1", "o")
	var wg sync.WaitGroup
	var mu sync.Mutex
	made, same := 0, map[string]bool{}
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, ok, err := st.CreateAccessRequest(ctx, store.AccessRequest{ID: fmt.Sprint("ar-", i), OwnerID: "o", SandboxID: "sb1",
				Hosts: []string{fmt.Sprint("h", i, ".org")}, State: "pending", CreatedAt: time.Now()}, 3)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && ok:
				made++
			case !errors.Is(err, store.ErrTooManyAccessRequests):
				t.Error(ok, err)
			}
		}()
		go func() {
			defer wg.Done()
			ar, _, err := st.CreateAccessRequest(ctx, store.AccessRequest{ID: fmt.Sprint("same-", i), OwnerID: "o", SandboxID: "sb1",
				Hosts: []string{"same.org"}, State: "pending", CreatedAt: time.Now()}, 0)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
				return
			}
			same[ar.ID] = true
		}()
	}
	wg.Wait()
	if made > 3 || len(same) != 1 {
		t.Fatalf("made %d of at most 3; the same hosts gave %v", made, same)
	}
	// Two decisions at once: one wins.
	var id string
	for id = range same {
	}
	errs := make(chan error, 2)
	for _, state := range []string{"approved", "denied"} {
		go func() { errs <- st.DecideAccessRequest(ctx, id, state, time.Now()) }()
	}
	e1, e2 := <-errs, <-errs
	if (e1 == nil) == (e2 == nil) || !errors.Is(errors.Join(e1, e2), store.ErrConflict) {
		t.Fatalf("two decisions: %v, %v", e1, e2)
	}
}

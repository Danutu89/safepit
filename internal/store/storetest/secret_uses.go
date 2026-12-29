package storetest

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func use(sec store.Secret) store.SecretUse {
	return store.SecretUse{Name: sec.Name, Version: sec.Version, WrittenAt: sec.UpdatedAt}
}

func written(t *testing.T, st store.Store, owner, name string) store.Secret {
	t.Helper()
	sec, err := st.WriteSecret(t.Context(), store.Secret{OwnerID: owner, Name: name, Domain: "x.org", Header: "H", Value: "v"}, nil)
	must(t, err)
	return sec
}

func testSecretUses(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	// Finer than Postgres keeps: what a write returns is what is read later.
	a, err := st.WriteSecret(ctx, store.Secret{OwnerID: "o1", Name: "a", Domain: "x.org", Header: "H", Value: "v", UpdatedAt: us(time.Now()).Add(789)}, nil)
	must(t, err)
	b := written(t, st, "o1", "b")
	theirs := written(t, st, "o2", "a")

	make := func(id, owner string, uses ...store.SecretUse) {
		t.Helper()
		sb := ownedSandbox(id, owner)
		sb.Uses = uses
		must(t, st.CreateSandbox(ctx, sb))
	}
	make("s1", "o1", use(a), use(b))
	make("s2", "o1", use(a))
	make("s3", "o1")
	make("s4", "o2", use(theirs))

	in := func(state int, want ...string) {
		t.Helper()
		list, err := st.ListSecretState(ctx, state)
		must(t, err)
		got := []string{}
		for _, sb := range list {
			got = append(got, sb.ID)
		}
		if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Fatalf("in state %d: %v, want %v", state, got, want)
		}
	}
	rollout := func(owner, name string, want store.SecretRollout) {
		t.Helper()
		got, err := st.SecretRollout(ctx, owner, name, 2)
		must(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s of %s: %+v, want %+v", name, owner, got, want)
		}
	}
	in(store.SecretsBehind)
	in(store.SecretsUnmatched)
	rollout("o1", "a", store.SecretRollout{Sandboxes: 2, Applied: 2})
	rollout("o1", "none", store.SecretRollout{})

	// A write is for the sandboxes of its owner that use the secret.
	a2 := written(t, st, "o1", "a")
	in(store.SecretsBehind, "s1", "s2")
	rollout("o1", "a", store.SecretRollout{Sandboxes: 2, Pending: []string{"s1", "s2"}})
	rollout("o1", "b", store.SecretRollout{Sandboxes: 1, Applied: 1})
	rollout("o2", "a", store.SecretRollout{Sandboxes: 1, Applied: 1})

	must(t, st.SetSandboxEgress(ctx, "s2", "p2", use(a2)))
	in(store.SecretsBehind, "s1")
	refused := use(a2)
	refused.Error = "no"
	must(t, st.SetSandboxEgress(ctx, "s1", "p1", use(b), refused))
	in(store.SecretsBehind)
	rollout("o1", "a", store.SecretRollout{Sandboxes: 2, Applied: 1, Failed: []store.FailedUse{{SandboxID: "s1", Error: "no"}}})

	// What nobody is sure of, or what is late, is sent again.
	must(t, st.SetSandboxEgress(ctx, "s2", "p2", store.SecretUse{Name: "a", Version: store.VersionUnknown}))
	in(store.SecretsBehind, "s2")
	must(t, st.SetSandboxEgress(ctx, "s2", "p2", use(a)))
	in(store.SecretsBehind, "s2")
	// Other writes of the sandbox leave that.
	sb, err := st.GetSandbox(ctx, "s2")
	must(t, err)
	if sb.EgressPolicy != "p2" || sb.SecretState != store.SecretsBehind {
		t.Fatalf("%+v", sb)
	}
	sb.State, sb.SecretState = "hibernated", store.SecretsSettled
	must(t, st.UpdateSandbox(ctx, sb))
	in(store.SecretsBehind, "s2")
	sb.State = "lost"
	must(t, st.UpdateSandbox(ctx, sb))
	in(store.SecretsBehind)
	rollout("o1", "a", store.SecretRollout{Sandboxes: 1, Failed: []store.FailedUse{{SandboxID: "s1", Error: "no"}}})
	sb.State = "running"
	must(t, st.UpdateSandbox(ctx, sb))

	// Stored again after it was deleted, it is another one, also with the
	// version of before.
	must(t, st.SetSandboxEgress(ctx, "s2", "p2", use(a2)))
	must(t, st.SetSandboxEgress(ctx, "s1", "p1", use(b)))
	in(store.SecretsBehind)
	must(t, st.DeleteSecret(ctx, "o1", "a"))
	in(store.SecretsBehind, "s2")
	rollout("o1", "a", store.SecretRollout{Sandboxes: 1, Pending: []string{"s2"}})
	must(t, st.SetSandboxEgress(ctx, "s2", "p2", store.SecretUse{Name: "a"}))
	in(store.SecretsBehind)
	rollout("o1", "a", store.SecretRollout{Sandboxes: 1, Applied: 1})
	must(t, st.SetSandboxEgress(ctx, "s2", "p2", use(a)))
	time.Sleep(time.Millisecond)
	if again := written(t, st, "o1", "a"); again.Version != a.Version {
		t.Fatalf("version %d", again.Version)
	}
	in(store.SecretsBehind, "s2")

	// A policy without the secret has nothing to wait for.
	must(t, st.SetSandboxEgress(ctx, "s2", "p2"))
	in(store.SecretsBehind)
	rollout("o1", "a", store.SecretRollout{})

	must(t, st.ReconcileSecretUses(ctx))
	in(store.SecretsBehind)
	rollout("o1", "b", store.SecretRollout{Sandboxes: 1, Applied: 1})
	must(t, st.DeleteSandbox(ctx, "s1"))
	must(t, st.ReconcileSecretUses(ctx))
	rollout("o1", "b", store.SecretRollout{})
	wantNotFound(t, st.SetSandboxEgress(ctx, "s1", "p1", use(b)))
}

// However writes of a secret meet sandboxes that are made with it or get it, no
// sandbox is left with an old one and nobody who knows.
func testSecretUsesConcurrent(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	first := written(t, st, "o1", "a")
	const n = 8
	var wg sync.WaitGroup
	do := func(f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(); err != nil {
				t.Error(err)
			}
		}()
	}
	for i := range n {
		sb := ownedSandbox(fmt.Sprintf("s%d", i), "o1")
		sb.Uses = []store.SecretUse{use(first)}
		do(func() error {
			if err := st.CreateSandbox(ctx, sb); err != nil {
				return err
			}
			return st.SetSandboxEgress(ctx, sb.ID, "p", use(first))
		})
		do(func() error {
			_, err := st.WriteSecret(ctx, store.Secret{OwnerID: "o1", Name: "a", Domain: "x.org", Header: "H", Value: "v"}, nil)
			return err
		})
	}
	wg.Wait()
	list, err := st.ListSecretState(ctx, store.SecretsBehind)
	must(t, err)
	if len(list) != n {
		t.Errorf("%d of %d sandboxes are known to be behind", len(list), n)
	}
}

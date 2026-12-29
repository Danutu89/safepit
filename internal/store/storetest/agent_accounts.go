package storetest

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

func account(owner, name string) store.Secret {
	return store.Secret{OwnerID: owner, Name: name, Config: "{}", Value: "sealed"}
}

func testAgentAccounts(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	write := func(owner, name string, makeDefault bool) store.AgentAccount {
		t.Helper()
		a, err := st.WriteAgentAccount(ctx, account(owner, name), nil, makeDefault)
		must(t, err)
		return a
	}
	is := func(owner string, want ...string) {
		t.Helper()
		list, err := st.ListAgentAccounts(ctx, owner)
		must(t, err)
		got := []string{}
		for _, a := range list {
			mark := ""
			if a.Default {
				mark = "*"
			}
			got = append(got, fmt.Sprintf("%s%s v%d", a.Name, mark, a.Version))
		}
		if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%s has %q, want %q", owner, got, want)
		}
	}
	is("o1")
	if !write("o1", "claude/work", false).Default {
		t.Error("the first is not the default")
	}
	write("o1", "claude/home", false)
	write("o1", "codex/work", false)
	write("o2", "claude/theirs", false)
	written(t, st, "o1", "claude") // a named secret
	is("o1", "claude/home v1", "claude/work* v1", "codex/work* v1")
	if a := write("o1", "claude/work", false); !a.Default || a.Version != 2 {
		t.Errorf("written again: %+v", a)
	}
	write("o1", "claude/home", true)
	is("o1", "claude/home* v2", "claude/work v2", "codex/work* v1")
	is("o2", "claude/theirs* v1")

	zero := int64(0)
	if _, err := st.WriteAgentAccount(ctx, account("o1", "claude/work"), &zero, true); !errors.Is(err, store.ErrConflict) {
		t.Errorf("over another version: %v", err)
	}
	is("o1", "claude/home* v2", "claude/work v2", "codex/work* v1")

	// Neither kind is taken for the other.
	secrets, err := st.ListSecrets(ctx, "")
	must(t, err)
	if len(secrets) != 1 || secrets[0].Name != "claude" {
		t.Errorf("among the secrets: %+v", secrets)
	}
	wantNotFound(t, st.DeleteSecret(ctx, "o1", "claude/work"))
	wantNotFound(t, st.DeleteAgentAccount(ctx, "o1", "claude"))
	wantNotFound(t, st.DeleteAgentAccount(ctx, "o1", "claude/theirs"))

	// A new token goes the way of a new value.
	sb := ownedSandbox("s1", "o1")
	sb.Uses = []store.SecretUse{use(write("o1", "claude/work", false).Secret)}
	must(t, st.CreateSandbox(ctx, sb))
	write("o1", "claude/work", false)
	ro, err := st.SecretRollout(ctx, "o1", "claude/work", 10)
	must(t, err)
	if ro.Sandboxes != 1 || len(ro.Pending) != 1 {
		t.Errorf("%+v", ro)
	}

	must(t, st.DeleteAgentAccount(ctx, "o1", "claude/work"))
	is("o1", "claude/home* v2", "codex/work* v1")
	write("o1", "claude/work", false)
	must(t, st.DeleteAgentAccount(ctx, "o1", "claude/home"))
	is("o1", "claude/work v1", "codex/work* v1") // nobody chose another
	must(t, st.DeleteAgentAccount(ctx, "o1", "claude/work"))
	if !write("o1", "claude/new", false).Default {
		t.Error("the first after none is not the default")
	}

	// However many come at once, one is the default.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.WriteAgentAccount(ctx, account("o3", fmt.Sprintf("agy/a%d", i)), nil, i%2 == 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	list, err := st.ListAgentAccounts(ctx, "o3")
	must(t, err)
	n := 0
	for _, a := range list {
		if a.Default {
			n++
		}
	}
	if len(list) != 8 || n != 1 {
		t.Errorf("%d accounts, %d defaults", len(list), n)
	}
}

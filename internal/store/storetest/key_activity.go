package storetest

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testKeyActivity(t *testing.T, st store.Store) {
	defer st.Close()
	ctx, now := t.Context(), us(time.Now())
	a := func(id, key, token, tool string, ago time.Duration) store.KeyActivity {
		return store.KeyActivity{ID: id, KeyID: key, TokenID: token, Type: "tool_call", Tool: tool, SandboxID: "s1", OK: tool != "exec", Client: `{"kind":"mcp"}`, At: now.Add(-ago)}
	}
	first, second, third := a("3", "k1", "", "create_sandbox", 3*time.Minute), a("2", "k1", "t1", "exec", 2*time.Minute), a("1", "k1", "", "read_file", time.Minute)
	other := a("4", "k2", "", "exec", time.Second)
	want := func(key, token string, since time.Time, limit int, want ...store.KeyActivity) {
		t.Helper()
		got, err := st.ListKeyActivity(ctx, key, token, since, limit)
		must(t, err)
		if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	long := now.Add(-time.Hour)
	want("k1", "", long, 10)
	must(t, st.AddKeyActivity(ctx, nil))
	must(t, st.AddKeyActivity(ctx, []store.KeyActivity{second, other}))
	must(t, st.AddKeyActivity(ctx, []store.KeyActivity{first, third}))
	want("k1", "", long, 10, third, second, first)
	want("k1", "", long, 2, third, second)
	want("k1", "", second.At, 10, third)
	want("k1", "t1", long, 10, second)
	want("k2", "", long, 10, other)
	want("t1", "", long, 10)

	must(t, st.PruneKeyActivity(ctx, second.At))
	want("k1", "", long, 10, third, second)

	var many []store.KeyActivity
	for i := range 250 {
		many = append(many, a(fmt.Sprintf("m%03d", i), "k3", "", "exec", 0))
	}
	must(t, st.AddKeyActivity(ctx, many))
	want("k3", "", long, 2, many[249], many[248]) // of the same moment, by id
	if got, err := st.ListKeyActivity(ctx, "k3", "", long, 1000); err != nil || len(got) != len(many) {
		t.Fatalf("%d of %d: %v", len(got), len(many), err)
	}
}

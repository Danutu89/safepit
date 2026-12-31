package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func testNodeLabels(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	n := store.Node{ID: "n", URL: "http://n", Runtime: "local", TokenHash: "h", State: "ready", LastHeartbeat: us(time.Now())}
	check := func(want proto.NodeLabels) {
		t.Helper()
		got, err := st.GetNode(ctx, "n")
		must(t, err)
		if !reflect.DeepEqual(got.Labels, want) {
			t.Fatalf("%#v, want %#v", got.Labels, want)
		}
	}
	write := func(l proto.NodeLabels) {
		t.Helper()
		n.Labels = l
		must(t, st.UpsertNode(ctx, n))
		if ns, ok := st.(interface {
			UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error)
		}); ok {
			if wrote, err := ns.UpsertNodeIfNotRevoked(ctx, n, n); err != nil || !wrote {
				t.Fatal(wrote, err)
			}
		}
	}
	write(nil)
	check(nil)
	// It was there before labels, and starts again with some.
	joined := proto.NodeLabels{"provider": "a", "kind": "vm"}
	write(joined)
	check(joined)
	write(nil) // an older gateway, or a heartbeat that read the row before
	check(joined)
	set := proto.NodeLabels{"provider": "b"}
	must(t, st.SetNodeLabels(ctx, "n", set))
	check(set)
	write(joined)
	check(set)
	// Taken away is not never said.
	must(t, st.SetNodeLabels(ctx, "n", nil))
	check(proto.NodeLabels{})
	write(joined)
	check(proto.NodeLabels{})

	wantNotFound(t, st.SetNodeLabels(ctx, "none", set))
	must(t, st.UpsertNode(ctx, store.Node{ID: "own", OwnerID: "o", Runtime: "local", State: "ready", LastHeartbeat: us(time.Now())}))
	if err := st.SetNodeLabels(ctx, "own", set); !errors.Is(err, store.ErrNodeOfAnother) {
		t.Fatalf("the node of an owner: %v", err)
	}
}

func testOwnerPools(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	must(t, st.CreateAPIKey(ctx, store.APIKey{ID: "k", OwnerID: "o", Hash: "h", CreatedAt: us(time.Now())}))
	check := func(want *proto.OwnerPools) {
		t.Helper()
		o, err := st.GetOwner(ctx, "o")
		must(t, err)
		k, err := st.LookupAPIKey(ctx, "h")
		must(t, err)
		l, err := st.ListOwners(ctx, store.OwnerPage{Limit: 9})
		must(t, err)
		if len(l) != 1 || k.Owner == nil || !reflect.DeepEqual(o.Pools, want) || !reflect.DeepEqual(k.Owner.Pools, want) || !reflect.DeepEqual(l[0].Pools, want) {
			t.Fatalf("%+v, by its key %+v, in the list %+v, want %+v", o.Pools, k.Owner, l, want)
		}
	}
	rule := &proto.OwnerPools{Allow: []proto.NodeLabels{{"kind": "vm"}, {"kind": "metal", "pool": "x"}}, Prefer: []proto.NodeLabels{{"kind": "vm"}}}
	_, err := st.SetOwner(ctx, "o", store.OwnerChange{Pools: rule})
	must(t, err)
	check(rule)
	// What else changes leaves it.
	_, err = st.SetOwner(ctx, "o", store.OwnerChange{Limits: &store.OwnerLimits{MaxSandboxes: limit(3)}})
	must(t, err)
	_, err = st.SuspendOwner(ctx, "o", "r", time.Now())
	must(t, err)
	_, err = st.ResumeOwner(ctx, "o", time.Now())
	must(t, err)
	check(rule)
	o, err := st.SetOwner(ctx, "o", store.OwnerChange{Pools: &proto.OwnerPools{}})
	must(t, err)
	if o.Pools != nil || *o.Limits.MaxSandboxes != 3 {
		t.Fatalf("%+v", o)
	}
	check(nil)
}

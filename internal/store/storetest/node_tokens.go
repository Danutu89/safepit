package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func testNodeTokenAdmin(t *testing.T, st store.Store) {
	defer st.Close()
	ns, ok := st.(store.NodeTokenStore)
	if !ok {
		t.Fatalf("%T does not implement NodeTokenStore", st)
	}
	ctx := context.Background()
	now := us(time.Now())
	must(t, st.UpsertNode(ctx, store.Node{
		ID: "n-tok", Runtime: "local", State: "ready", TokenHash: store.HashKey("spn_cur"),
		TokenEnc: "enc-cur", PendingTokenHash: store.HashKey("spn_pending"), PendingTokenEnc: "enc-pend",
		TokenIssuedAt: now, PendingTokenIssuedAt: now, LastHeartbeat: now, CreatedAt: now,
	}))
	if err := ns.RequestNodeTokenRotation(ctx, "n-tok"); err != nil {
		t.Fatal(err)
	}
	n, err := st.GetNode(ctx, "n-tok")
	must(t, err)
	if !n.TokenRotate {
		t.Fatal("TokenRotate not set")
	}
	if err := ns.RequestNodeTokenRotation(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rotate missing: %v", err)
	}
	if err := ns.ClearNodeTokenRotation(ctx, "n-tok"); err != nil {
		t.Fatal(err)
	}
	n, _ = st.GetNode(ctx, "n-tok")
	if n.TokenRotate {
		t.Fatal("TokenRotate not cleared")
	}
	// A write made from a row whose tokens were replaced since changes nothing.
	if hs, ok := st.(store.NodeHeartbeatStore); ok {
		for _, stale := range []store.Node{
			{TokenHash: store.HashKey("spn_old"), PendingTokenHash: n.PendingTokenHash},
			{TokenHash: n.TokenHash},
		} {
			late := n
			late.Sandboxes = 99
			if wrote, err := hs.UpsertNodeIfNotRevoked(ctx, late, stale); err != nil || wrote {
				t.Fatalf("write over other tokens: %v %v", wrote, err)
			}
		}
		if wrote, err := hs.UpsertNodeIfNotRevoked(ctx, n, n); err != nil || !wrote {
			t.Fatalf("write over the row read: %v %v", wrote, err)
		}
		if got, _ := st.GetNode(ctx, "n-tok"); got.Sandboxes != 0 {
			t.Fatalf("refused write left its mark: %+v", got)
		}
	}
	if err := ns.RevokeNodeToken(ctx, "n-tok", now); err != nil {
		t.Fatal(err)
	}
	// A concurrent heartbeat must not resurrect a revoked node.
	n.State = "ready"
	if hs, ok := st.(store.NodeHeartbeatStore); ok {
		wrote, err := hs.UpsertNodeIfNotRevoked(ctx, n, n)
		if err != nil {
			t.Fatal(err)
		}
		if wrote {
			t.Fatal("guarded upsert resurrected a revoked node")
		}
	}
	n, err = st.GetNode(ctx, "n-tok")
	must(t, err)
	if n.State != "revoked" || n.TokenHash != "" || n.TokenEnc != "" || n.PendingTokenHash != "" || n.PendingTokenEnc != "" || n.TokenRotate || !n.PendingTokenIssuedAt.IsZero() {
		t.Fatalf("node after revoke: %+v", n)
	}
	if time.Since(n.LastHeartbeat) < time.Hour {
		t.Fatalf("revoked node heartbeat not stale: %v", n.LastHeartbeat)
	}
	if err := ns.RevokeNodeToken(ctx, "missing", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoke missing: %v", err)
	}
}

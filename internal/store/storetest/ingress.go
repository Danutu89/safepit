package storetest

import (
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

func testSandboxIngress(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := t.Context()
	ownersReady(t, st)
	sb := ownedSandbox("s1", "o1")
	must(t, st.CreateSandbox(ctx, sb))
	must(t, st.SetSandboxIngress(ctx, "s1", `{"port":80}`))
	// Who read it before that writes it back.
	must(t, st.UpdateSandbox(ctx, sb))
	got, err := st.GetSandbox(ctx, "s1")
	must(t, err)
	if got.Ingress != `{"port":80}` {
		t.Fatalf("ingress: %q", got.Ingress)
	}
	must(t, st.DeleteSandbox(ctx, "s1"))
	wantNotFound(t, st.SetSandboxIngress(ctx, "s1", ""))
	wantNotFound(t, st.SetSandboxIngress(ctx, "none", ""))
}

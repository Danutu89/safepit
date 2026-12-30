package storetest

import (
	"context"
	"errors"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

func testDeletedSandbox(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k"}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready"}))
	must(t, st.CreateSandbox(ctx, store.Sandbox{ID: "sb1", OwnerID: "o", APIKeyID: "k1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running"}))
	d := st.(store.DeletedStore)
	for _, id := range []string{"sb1", "sb2"} {
		if _, err := d.GetDeletedSandbox(ctx, id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s, which was not deleted: %v", id, err)
		}
	}
	must(t, st.DeleteSandbox(ctx, "sb1"))
	sb, err := d.GetDeletedSandbox(ctx, "sb1")
	must(t, err)
	if sb.ID != "sb1" || sb.OwnerID != "o" || sb.APIKeyID != "k1" || sb.NodeID != "n1" || sb.DeletedAt == nil {
		t.Errorf("got %+v", sb)
	}
}

package store_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// The budget counts the rows a query returns, not those it goes through: these
// answer from an index, without a sort and without a look at every sandbox.
func TestReadsOfManySandboxesUseAnIndex(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	first := store.SandboxPage{OwnerID: "o", Limit: 100}
	next := first
	next.After = store.SandboxCursor{CreatedAt: time.Now(), ID: "s"}
	for name, c := range map[string]struct {
		read string
		page store.SandboxPage
		want string
	}{
		"the count of each node":  {"count", first, "USING COVERING INDEX sandboxes_node_state"},
		"the sandboxes of a node": {"node", first, "USING INDEX sandboxes_node_state (node_id=?)"},
		"the first page":          {"page", first, "USING INDEX sandboxes_owner_created (owner_id=?)"},
		"what is due":             {"due", first, "USING INDEX webhook_deliveries_due (next_attempt<?)"},
		"the next page":           {"page", next, "USING INDEX sandboxes_owner_created (owner_id=? AND (created_at,id)>(?,?))"},
	} {
		plan, err := store.PlanOf(t.Context(), st, c.read, c.page)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, c.want) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: %swant %s, and no sort", name, plan, c.want)
		}
	}
}

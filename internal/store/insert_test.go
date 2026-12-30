package store_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// The JSON of a sandbox goes in the column for it. SQLite takes anything in any
// column, so only Postgres would say that it doesn't.
func TestSandboxInsertsMatchTheirColumns(t *testing.T) {
	parts := regexp.MustCompile(`^INSERT INTO sandboxes \((.*)\) VALUES \((.*)\)$`)
	for _, pg := range []bool{true, false} {
		for n, q := range store.SandboxInserts(pg) {
			m := parts.FindStringSubmatch(q)
			if m == nil {
				t.Fatal(q)
			}
			cols, exprs := strings.Split(m[1], ", "), strings.Split(m[2], ", ")
			if len(cols) != len(exprs) {
				t.Fatalf("%d columns and %d values: %s", len(cols), len(exprs), q)
			}
			seen := map[string]bool{}
			for i, c := range cols {
				want := "?"
				switch {
				case pg && c == "metadata":
					want = "CAST(? AS jsonb)"
				case n == 0 && c == "template_id": // CreateSandbox refuses a template that is gone
					want = "(SELECT id FROM templates WHERE id = ?)"
					if pg {
						want = "(SELECT id FROM templates WHERE id = ? FOR KEY SHARE)"
					}
				}
				if exprs[i] != want || seen[c] {
					t.Errorf("postgres %v: %s gets %s, want %s once", pg, c, exprs[i], want)
				}
				seen[c] = true
			}
			if !seen["metadata"] || !seen["ingress"] || !seen["volumes"] || !seen["services"] {
				t.Errorf("columns are missing: %s", m[1])
			}
		}
	}
}

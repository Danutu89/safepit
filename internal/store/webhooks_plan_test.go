package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What is due comes from its index in order, whatever is left out of it.
func TestDueDeliveriesUseAnIndex(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q, args := s.dueQuery(time.Now(), 500, DueSkip{Owners: []string{"o"}, Webhooks: []string{"w1", "w2"}})
	rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	plan := ""
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := "USING INDEX webhook_deliveries_due (next_attempt<?)"; !strings.Contains(plan, want) || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("%swant %s, and no sort", plan, want)
	}
}

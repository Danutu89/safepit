package store

import (
	"context"
	"time"
)

// PlanOfAccount is how SQLite runs what is asked about an owner with many
// sandboxes, or about many owners.
func PlanOfAccount(ctx context.Context, s *SQL, read string) (plan string, err error) {
	var q string
	var args []any
	no, yes := false, true
	usage := UsageQuery{From: time.Now().Add(-30 * 24 * time.Hour), To: time.Now(), BySandbox: true, Per: 24 * time.Hour, Limit: 101}
	switch read {
	case "count":
		q, args = countQuery, []any{"k", "o", "o"}
	case "use":
		q, args = useQuery, []any{"o", "o", 0, "o", "o", "o"}
	case "live":
		q, args = liveQuery, []any{"o"}
	case "key":
		q, args = s.pageQuery(SandboxPage{OwnerID: "o", APIKeyID: "k", Limit: 100})
	case "owners":
		q, args = s.ownersQuery(OwnerPage{After: "o", Limit: 101})
	case "owners active":
		q, args = s.ownersQuery(OwnerPage{After: "o", Limit: 101, Suspended: &no})
	case "suspended":
		q, args = s.ownersQuery(OwnerPage{After: "o", Limit: 101, Suspended: &yes})
	case "usage":
		q, args = s.sumQuery(usage)
	case "usage next":
		usage.After = &UsageItem{OwnerID: "o", SandboxID: "s", Start: usage.From}
		q, args = s.sumQuery(usage)
	case "disks":
		usage.After = &UsageItem{OwnerID: "o", SandboxID: "s", Start: usage.From}
		q, args = diskQuery(usage)
	}
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return "", err
		}
		plan += detail + "\n"
	}
	return plan, rows.Err()
}

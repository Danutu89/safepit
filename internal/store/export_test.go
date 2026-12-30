package store

import (
	"context"
	"database/sql"
	"time"
)

// OpenSQLiteWith is OpenSQLite through another database/sql driver, one that
// counts what the store does.
func OpenSQLiteWith(driver, path string) (*SQL, error) {
	db, err := sql.Open(driver, NewSQLiteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &SQL{db: db}
	if err := s.init(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// PlanOf is how SQLite runs the reads that must not grow with the sandboxes of
// others.
func PlanOf(ctx context.Context, s *SQL, read string, page SandboxPage) (plan string, err error) {
	q, args := s.pageQuery(page)
	switch read {
	case "count":
		q, args = countByNodeQuery, nil
	case "node":
		q, args = nodeSandboxesQuery, []any{"n1"}
	case "due":
		q, args = s.dueQuery(time.Now(), 500, DueSkip{Owners: []string{"o"}, Webhooks: []string{"w1", "w2"}})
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

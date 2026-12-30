package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrTemplateGone is the error of a sandbox, an imported image or the default of
// an owner whose template isn't there.
var ErrTemplateGone = errors.New("store: the template does not exist")

// TemplateInUseError says what needs a template that was to be deleted.
type TemplateInUseError struct {
	Sandboxes int // live ones, lost and queued ones too
	Snapshots int // without those that failed
	Owners    int // whose default it is
}

func (e *TemplateInUseError) Error() string {
	var by []string
	for _, c := range []struct {
		n         int
		one, many string
	}{
		{e.Sandboxes, "sandbox", "sandboxes"},
		{e.Snapshots, "snapshot", "snapshots"},
		{e.Owners, "owner whose default it is", "owners whose default it is"},
	} {
		switch {
		case c.n == 1:
			by = append(by, "1 "+c.one)
		case c.n > 1:
			by = append(by, fmt.Sprintf("%d %s", c.n, c.many))
		}
	}
	return "the template is in use by " + strings.Join(by, ", ")
}

func (e *TemplateInUseError) orNil() error {
	if *e == (TemplateInUseError{}) {
		return nil
	}
	return e
}

// ---- memory ----

func (m *Memory) CreateTemplate(ctx context.Context, t Template) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, old := range m.data.Templates {
		if old.ID == t.ID || old.Name == t.Name {
			return ErrConflict
		}
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	m.data.Templates[t.ID] = t
	return m.persist()
}

func (m *Memory) DeleteTemplate(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var use TemplateInUseError
	for _, sb := range m.data.Sandboxes {
		if sb.TemplateID == id && sb.DeletedAt == nil {
			use.Sandboxes++
		}
	}
	for _, w := range m.data.Queue {
		if w.Sandbox.TemplateID == id && !w.Placed {
			use.Sandboxes++
		}
	}
	for _, sn := range m.data.Snapshots {
		if sn.TemplateID == id && sn.State != "error" {
			use.Snapshots++
		}
	}
	for _, o := range m.data.Owners {
		if o.DefaultTemplate == id {
			use.Owners++
		}
	}
	if err := use.orNil(); err != nil {
		return err
	}
	if _, ok := m.data.Templates[id]; !ok {
		return ErrNotFound
	}
	delete(m.data.Templates, id)
	return m.persist()
}

// ---- SQL ----

// templatesSchema is migration 38. Until then a sandbox referred to its template
// on Postgres, also one that ended: its row stays for the history, and would
// keep the template. insertSandboxRow checks what the reference did.
func templatesSchema(pg bool) string {
	add, drop := "ADD COLUMN", ""
	if pg {
		add, drop = "ADD COLUMN IF NOT EXISTS", "ALTER TABLE sandboxes DROP CONSTRAINT IF EXISTS sandboxes_template_id_fkey;\n"
	}
	return drop + `ALTER TABLE templates ` + add + ` disk_mib INTEGER NOT NULL DEFAULT 0;
ALTER TABLE templates ` + add + ` description TEXT NOT NULL DEFAULT ''
`
}

const (
	templateCols   = "id, name, rootfs_key, kernel_key, snapshot_key, vcpus, memory_mib, disk_mib, description, created_at"
	insertTemplate = "INSERT INTO templates (" + templateCols + ") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
)

func (s *SQL) templateArgs(t Template) []any {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	return []any{t.ID, t.Name, t.RootfsKey, t.KernelKey, nullStr(t.SnapshotKey), t.VCPUs, t.MemoryMiB, t.DiskMiB, t.Description, s.timeArg(t.CreatedAt)}
}

func (s *SQL) CreateTemplate(ctx context.Context, t Template) error {
	return affectedOr(ErrConflict)(s.exec(ctx, insertTemplate+" ON CONFLICT DO NOTHING", s.templateArgs(t)...))
}

// affectedOr is an error for a statement that changed nothing.
func affectedOr(none error) func(sql.Result, error) error {
	return func(res sql.Result, err error) error {
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		return none
	}
}

// needTemplate returns ErrTemplateGone when there is no such template. On Postgres
// it keeps DeleteTemplate out until the transaction ends, like templateExpr.
func (s *SQL) needTemplate(ctx context.Context, tx *sql.Tx, id string) error {
	q := "SELECT 1 FROM templates WHERE id = ?"
	if s.pg {
		q += " FOR KEY SHARE"
	}
	var one int
	err := tx.QueryRowContext(ctx, s.rebind(q), id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTemplateGone
	}
	return err
}

// templateExpr is the template_id of a new sandbox: NULL, which the column
// refuses, when there is no such template. On Postgres it keeps DeleteTemplate
// out until the transaction ends; SQLite has one writer at a time.
func (s *SQL) templateExpr() string {
	if s.pg {
		return "(SELECT id FROM templates WHERE id = ? FOR KEY SHARE)"
	}
	return "(SELECT id FROM templates WHERE id = ?)"
}

// isNoTemplateErr reports whether a sandbox was refused for templateExpr.
func isNoTemplateErr(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "23502" && pg.ColumnName == "template_id"
	}
	return err != nil && strings.Contains(err.Error(), "NOT NULL constraint failed: sandboxes.template_id")
}

func (s *SQL) DeleteTemplate(ctx context.Context, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		q := "SELECT 1 FROM templates WHERE id = ?"
		if s.pg {
			q += " FOR UPDATE" // see templateExpr
		}
		var one int
		found := tx.QueryRowContext(ctx, s.rebind(q), id).Scan(&one)
		if found != nil && !errors.Is(found, sql.ErrNoRows) {
			return found
		}
		var use TemplateInUseError
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT
			(SELECT COUNT(*) FROM sandboxes WHERE template_id = ? AND deleted_at IS NULL),
			(SELECT COUNT(*) FROM snapshots WHERE template_id = ? AND state <> 'error'),
			(SELECT COUNT(*) FROM owners WHERE default_template = ?)`), id, id, id).Scan(&use.Sandboxes, &use.Snapshots, &use.Owners); err != nil {
			return err
		}
		queue, err := s.queue(ctx, tx, "")
		if err != nil {
			return err
		}
		for _, w := range queue {
			if w.Sandbox.TemplateID == id && !w.Placed {
				use.Sandboxes++
			}
		}
		if err := use.orNil(); err != nil {
			return err
		}
		if found != nil {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, s.rebind("DELETE FROM templates WHERE id = ?"), id)
		return err
	})
}

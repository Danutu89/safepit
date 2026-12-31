package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// Snapshot is the control-plane record of a named snapshot: where its data is
// and what a sandbox made from it needs.
type Snapshot struct {
	ID      string `json:"id"`
	OwnerID string `json:"owner_id"`
	Name    string `json:"name"` // unique for its owner
	// APIKeyID is the key that made it.
	APIKeyID string `json:"api_key_id,omitempty"`
	// NodeID is the node that wrote the data; Shared says that it is in the
	// store that all the nodes with a shared one read.
	NodeID  string `json:"node_id"`
	Shared  bool   `json:"shared,omitempty"`
	Runtime string `json:"runtime"`
	// CPUTemplate is that of the node; it matters only with a memory in it.
	CPUTemplate string `json:"cpu_template,omitempty"`
	TemplateID  string `json:"template_id"`
	// RootOnly: the files, without the memory and the processes.
	RootOnly bool `json:"root_only,omitempty"`
	// SourceID is the sandbox it was saved from; Image, the one it was
	// imported from.
	SourceID string `json:"source_id,omitempty"`
	Image    string `json:"image,omitempty"`
	State    string `json:"state"` // creating | ready | error
	Error    string `json:"error,omitempty"`

	VCPUs     int   `json:"vcpus,omitempty"`
	MemoryMiB int   `json:"memory_mib,omitempty"`
	DiskMiB   int   `json:"disk_mib,omitempty"`
	SizeBytes int64 `json:"size_bytes,omitempty"`
	// Config is JSON that who calls the store writes and reads.
	Config string `json:"config,omitempty"`
	// Key is for the files in a shared store. The gateway fills it in: the store
	// has it in a table of its own, encrypted (SnapshotKeyStore).
	Key       *proto.SnapshotKey `json:"-"`
	CreatedAt time.Time          `json:"created_at"`
	UpdatedAt time.Time          `json:"updated_at"`
}

// ErrTooManySnapshots is returned by CreateSnapshot at the owner's limit.
var ErrTooManySnapshots = errors.New("store: too many snapshots")

func (m *Memory) CreateSnapshot(ctx context.Context, sn Snapshot, limit int, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	owned, sameID := 0, false
	for _, o := range m.data.Snapshots {
		sameID = sameID || o.ID == sn.ID
		if o.OwnerID != sn.OwnerID {
			continue
		}
		if o.Name == sn.Name {
			return ErrConflict
		}
		owned++
	}
	var limits OwnerLimits
	if o := m.owner(sn.OwnerID); o != nil {
		limits = o.Limits
	}
	if err := limits.checkSnapshots(owned, limit); err != nil {
		return err
	}
	if sameID {
		return ErrConflict
	}
	if err := m.mayUseNode(sn.NodeID, sn.OwnerID); err != nil {
		return err
	}
	if o := m.owner(sn.OwnerID); o != nil {
		if err := cmp.Or(o.checkSuspended(), o.Limits.checkNewSnapshot(m.useOfOwner(o.ID).storage())); err != nil {
			return err
		}
	}
	sn.UpdatedAt = time.Now().UTC()
	if sn.CreatedAt.IsZero() {
		sn.CreatedAt = sn.UpdatedAt
	}
	m.data.Snapshots = append(m.data.Snapshots, sn)
	m.addEvents(evs...)
	return m.persist()
}

func (m *Memory) GetSnapshot(ctx context.Context, ownerID, ref string) (Snapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var byName *Snapshot
	for i, o := range m.data.Snapshots {
		switch {
		case o.OwnerID != ownerID:
		case o.ID == ref:
			return o, nil
		case o.Name == ref:
			byName = &m.data.Snapshots[i]
		}
	}
	if byName == nil {
		return Snapshot{}, ErrNotFound
	}
	return *byName, nil
}

func (m *Memory) ListSnapshots(ctx context.Context, ownerID string) ([]Snapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Snapshot{}
	for _, o := range m.data.Snapshots {
		if ownerID == "" || o.OwnerID == ownerID {
			out = append(out, o)
		}
	}
	sortSnapshots(out)
	return out, nil
}

func (m *Memory) FinishSnapshot(ctx context.Context, sn Snapshot, evs ...func(Snapshot) Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.Snapshots, func(o Snapshot) bool { return o.ID == sn.ID })
	if i < 0 || m.data.Snapshots[i].State != "creating" {
		return ErrNotFound
	}
	o := m.data.Snapshots[i]
	var over error
	if w := m.owner(o.OwnerID); w != nil && sn.State == "ready" {
		if over = w.Limits.checkSnapshot(sn, m.useOfOwner(w.ID).storage()); over != nil {
			sn = sn.failed(over)
		}
	}
	o.State, o.Error, o.Config, o.SizeBytes = sn.State, sn.Error, sn.Config, sn.SizeBytes
	o.Shared, o.CPUTemplate = sn.Shared, sn.CPUTemplate
	o.VCPUs, o.MemoryMiB, o.DiskMiB = sn.VCPUs, sn.MemoryMiB, sn.DiskMiB
	o.UpdatedAt = time.Now().UTC()
	m.data.Snapshots[i] = o
	for _, ev := range evs {
		m.addEvents(ev(sn))
	}
	return cmp.Or(m.persist(), over)
}

func (m *Memory) DeleteSnapshot(ctx context.Context, id string, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.data.Snapshots)
	m.data.Snapshots = slices.DeleteFunc(m.data.Snapshots, func(o Snapshot) bool { return o.ID == id })
	if len(m.data.Snapshots) == n {
		return ErrNotFound
	}
	m.addEvents(evs...)
	return m.persist()
}

func sortSnapshots(l []Snapshot) {
	slices.SortFunc(l, func(a, b Snapshot) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
}

// snapshotsSchema is migration 17.
func snapshotsSchema(pg bool) string {
	at, flag := "INTEGER", "INTEGER NOT NULL DEFAULT 0"
	if pg {
		at, flag = "TIMESTAMPTZ", "BOOLEAN NOT NULL DEFAULT false"
	}
	return `
CREATE TABLE IF NOT EXISTS snapshots (
    id            TEXT PRIMARY KEY,
    owner_id      TEXT NOT NULL,
    name          TEXT NOT NULL,
    api_key_id    TEXT NOT NULL DEFAULT '',
    node_id       TEXT NOT NULL,
    shared        ` + flag + `,
    runtime       TEXT NOT NULL,
    cpu_template  TEXT NOT NULL DEFAULT '',
    template_id   TEXT NOT NULL,
    root_only     ` + flag + `,
    source_id     TEXT NOT NULL DEFAULT '',
    image         TEXT NOT NULL DEFAULT '',
    state         TEXT NOT NULL,
    error         TEXT NOT NULL DEFAULT '',
    vcpus         INTEGER NOT NULL DEFAULT 0,
    memory_mib    INTEGER NOT NULL DEFAULT 0,
    disk_mib      INTEGER NOT NULL DEFAULT 0,
    size_bytes    BIGINT NOT NULL DEFAULT 0,
    config        TEXT NOT NULL DEFAULT '',
    created_at    ` + at + ` NOT NULL,
    updated_at    ` + at + ` NOT NULL,
    UNIQUE (owner_id, name)
);
`
}

const (
	snapshotCols   = "id, owner_id, name, api_key_id, node_id, shared, runtime, cpu_template, template_id, root_only, source_id, image, state, error, vcpus, memory_mib, disk_mib, size_bytes, config, created_at, updated_at"
	insertSnapshot = "INSERT INTO snapshots (" + snapshotCols + ") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
)

func (s *SQL) snapshotArgs(sn Snapshot) []any {
	return []any{sn.ID, sn.OwnerID, sn.Name, sn.APIKeyID, sn.NodeID, s.boolArg(sn.Shared), sn.Runtime, sn.CPUTemplate, sn.TemplateID,
		s.boolArg(sn.RootOnly), sn.SourceID, sn.Image, sn.State, sn.Error, sn.VCPUs, sn.MemoryMiB, sn.DiskMiB, sn.SizeBytes, sn.Config,
		s.timeArg(sn.CreatedAt), s.timeArg(sn.UpdatedAt)}
}

func (s *SQL) CreateSnapshot(ctx context.Context, sn Snapshot, limit int, evs ...Event) error {
	sn.UpdatedAt = time.Now().UTC()
	if sn.CreatedAt.IsZero() {
		sn.CreatedAt = sn.UpdatedAt
	}
	return s.ownerTx(ctx, sn.OwnerID, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, "snapshots/"+sn.OwnerID); err != nil {
			return err
		}
		if err := s.txLock(ctx, tx, ownerLock(sn.OwnerID)); err != nil {
			return err
		}
		var owned, same int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*), COALESCE(SUM(CASE WHEN name = ? THEN 1 ELSE 0 END), 0) FROM snapshots WHERE owner_id = ?"),
			sn.Name, sn.OwnerID).Scan(&owned, &same); err != nil {
			return err
		}
		if same > 0 {
			return ErrConflict
		}
		o, err := s.decided(ctx, tx, sn.OwnerID)
		if err != nil {
			return err
		}
		var limits OwnerLimits
		if o != nil {
			limits = o.Limits
		}
		if err := limits.checkSnapshots(owned, limit); err != nil {
			return err
		}
		if err := o.checkSuspended(); err != nil {
			return err
		}
		if o != nil {
			if err := s.checkStorageTx(ctx, tx, o.ID, o.Limits, OwnerLimits.checkNewSnapshot); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, s.rebind(insertSnapshot), s.snapshotArgs(sn)...)
		if isUniqueErr(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
}

func (s *SQL) GetSnapshot(ctx context.Context, ownerID, ref string) (Snapshot, error) {
	l, err := s.snapshots(ctx, "SELECT "+snapshotCols+" FROM snapshots WHERE owner_id = ? AND (id = ? OR name = ?)", ownerID, ref, ref)
	if err != nil {
		return Snapshot{}, err
	}
	if len(l) == 0 {
		return Snapshot{}, ErrNotFound
	}
	if i := slices.IndexFunc(l, func(o Snapshot) bool { return o.ID == ref }); i > 0 {
		return l[i], nil
	}
	return l[0], nil
}

func (s *SQL) ListSnapshots(ctx context.Context, ownerID string) ([]Snapshot, error) {
	q, args := "SELECT "+snapshotCols+" FROM snapshots", []any(nil)
	if ownerID != "" {
		q, args = q+" WHERE owner_id = ?", []any{ownerID}
	}
	return s.snapshots(ctx, q, args...)
}

func (s *SQL) snapshots(ctx context.Context, q string, args ...any) ([]Snapshot, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Snapshot{}
	for rows.Next() {
		var sn Snapshot
		var shared, rootOnly, created, updated any
		if err := rows.Scan(&sn.ID, &sn.OwnerID, &sn.Name, &sn.APIKeyID, &sn.NodeID, &shared, &sn.Runtime, &sn.CPUTemplate, &sn.TemplateID,
			&rootOnly, &sn.SourceID, &sn.Image, &sn.State, &sn.Error, &sn.VCPUs, &sn.MemoryMiB, &sn.DiskMiB, &sn.SizeBytes, &sn.Config,
			&created, &updated); err != nil {
			return nil, fmt.Errorf("store: snapshots: %w", err)
		}
		sn.Shared, sn.RootOnly = scanBool(shared), scanBool(rootOnly)
		sn.CreatedAt, sn.UpdatedAt = scanTime(created), scanTime(updated)
		out = append(out, sn)
	}
	sortSnapshots(out)
	return out, rows.Err()
}

func (s *SQL) FinishSnapshot(ctx context.Context, sn Snapshot, evs ...func(Snapshot) Event) error {
	var over error
	err := s.ownerTx(ctx, sn.OwnerID, func(tx *sql.Tx) error {
		over = nil
		if sn.State == "ready" {
			if err := s.txLock(ctx, tx, ownerLock(sn.OwnerID)); err != nil {
				return err
			}
			o, err := s.decided(ctx, tx, sn.OwnerID)
			if err != nil {
				return err
			}
			if o != nil {
				check := func(l OwnerLimits, used int64) error { return l.checkSnapshot(sn, used) }
				if over = cmp.Or(check(OwnerLimits{MaxDiskMiBPerSandbox: o.Limits.MaxDiskMiBPerSandbox}, 0), s.checkStorageTx(ctx, tx, o.ID, o.Limits, check)); over != nil {
					if !errors.As(over, new(*LimitError)) {
						return over
					}
				}
			}
		}
		put := sn
		if over != nil {
			put = sn.failed(over)
		}
		if err := affected(tx.ExecContext(ctx, s.rebind(`UPDATE snapshots SET state = ?, error = ?, shared = ?, cpu_template = ?, config = ?, size_bytes = ?, vcpus = ?, memory_mib = ?, disk_mib = ?, updated_at = ?
			WHERE id = ? AND state = 'creating'`),
			put.State, put.Error, s.boolArg(put.Shared), put.CPUTemplate, put.Config, put.SizeBytes, put.VCPUs, put.MemoryMiB, put.DiskMiB, s.timeArg(time.Now().UTC()), put.ID)); err != nil {
			return err
		}
		var add []Event
		for _, ev := range evs {
			add = append(add, ev(put))
		}
		return s.addEvents(ctx, tx, add...)
	})
	return cmp.Or(err, over)
}

func (s *SQL) DeleteSnapshot(ctx context.Context, id string, evs ...Event) error {
	const q = "DELETE FROM snapshots WHERE id = ?"
	if len(evs) == 0 {
		return affected(s.exec(ctx, q, id))
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := affected(tx.ExecContext(ctx, s.rebind(q), id)); err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
}

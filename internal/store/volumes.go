package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Volume is the control-plane record of a disk that outlives its sandboxes. The
// disk itself is on one node.
type Volume struct {
	ID      string `json:"id"`
	OwnerID string `json:"owner_id"`
	Name    string `json:"name"` // unique for its owner
	// APIKeyID is the key that made it.
	APIKeyID string `json:"api_key_id,omitempty"`
	NodeID   string `json:"node_id"`
	SizeMiB  int    `json:"size_mib"`
	State    string `json:"state"` // creating | ready | deleting
	// SandboxID is the live sandbox that has it. A sandbox that is deleted or lost
	// has nothing: reads leave it out.
	SandboxID string    `json:"sandbox_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ErrTooManyVolumes is returned by CreateVolume at the owner's limit.
var ErrTooManyVolumes = errors.New("store: too many volumes")

// ErrVolumeInUse is a volume that a live sandbox has.
var ErrVolumeInUse = errors.New("store: the volume is in use")

// VolumeStore has the volumes of the owners.
type VolumeStore interface {
	// CreateVolume returns ErrConflict when the owner has one of that name,
	// ErrTooManyVolumes when they have limit of them (0 = no limit), a
	// *LimitError when it doesn't fit in their storage, and a *SuspendedError.
	CreateVolume(ctx context.Context, v Volume, limit int) error
	// GetVolume finds the owner's by its id or its name.
	GetVolume(ctx context.Context, ownerID, ref string) (Volume, error)
	// ListVolumes returns an owner's ("" = of all), the oldest first.
	ListVolumes(ctx context.Context, ownerID string) ([]Volume, error)
	// SetVolumeState moves a volume that no sandbox has from one state to another:
	// ErrVolumeInUse, or ErrNotFound when it isn't in the state from.
	SetVolumeState(ctx context.Context, id, from, to string) error
	// ResizeVolume writes the size of a ready volume that no sandbox has, with the
	// errors of SetVolumeState, and a *LimitError when more doesn't fit in the
	// storage of the owner.
	ResizeVolume(ctx context.Context, id string, sizeMiB int) error
	// AcquireVolume gives a ready volume to a sandbox, whose row must exist by
	// then. ErrVolumeInUse: another live one has it.
	AcquireVolume(ctx context.Context, id, sandboxID string) error
	DeleteVolume(ctx context.Context, id string) error
}

// checkVolume is for a volume that takes more bytes, beside what else there is.
func (l OwnerLimits) checkVolume(more, others int64) error {
	most, ok := Limited(l.MaxStorageMiB)
	if !ok || more <= 0 || others+more <= int64(most)<<20 {
		return nil
	}
	return &LimitError{Name: LimitStorage, Max: int64(most), Used: mib(others), Asked: mib(more)}
}

func sortVolumes(l []Volume) {
	slices.SortFunc(l, func(a, b Volume) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
}

// ---- memory ----

// held is v without a sandbox that is gone. Caller holds m.mu.
func (m *Memory) held(v Volume) Volume {
	if s, ok := m.data.Sandboxes[v.SandboxID]; !ok || s.DeletedAt != nil || s.State == "lost" {
		v.SandboxID = ""
	}
	return v
}

func (m *Memory) CreateVolume(ctx context.Context, v Volume, limit int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	owned, sameID := 0, false
	for _, o := range m.data.Volumes {
		sameID = sameID || o.ID == v.ID
		if o.OwnerID != v.OwnerID {
			continue
		}
		if o.Name == v.Name {
			return ErrConflict
		}
		owned++
	}
	if limit > 0 && owned >= limit {
		return ErrTooManyVolumes
	}
	if sameID {
		return ErrConflict
	}
	if o := m.owner(v.OwnerID); o != nil {
		if err := cmp.Or(o.checkSuspended(), o.Limits.checkVolume(int64(v.SizeMiB)<<20, m.useOfOwner(o.ID).storage())); err != nil {
			return err
		}
	}
	v.SandboxID, v.UpdatedAt = "", time.Now().UTC()
	if v.CreatedAt.IsZero() {
		v.CreatedAt = v.UpdatedAt
	}
	m.data.Volumes = append(m.data.Volumes, v)
	return m.persist()
}

func (m *Memory) GetVolume(ctx context.Context, ownerID, ref string) (Volume, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return pickVolume(m.volumes(func(v Volume) bool { return v.OwnerID == ownerID && (v.ID == ref || v.Name == ref) }), ref)
}

// pickVolume is the one that ref means: an id wins over a name that looks like it.
func pickVolume(l []Volume, ref string) (Volume, error) {
	if len(l) == 0 {
		return Volume{}, ErrNotFound
	}
	return l[max(slices.IndexFunc(l, func(v Volume) bool { return v.ID == ref }), 0)], nil
}

func (m *Memory) ListVolumes(ctx context.Context, ownerID string) ([]Volume, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.volumes(func(v Volume) bool { return ownerID == "" || v.OwnerID == ownerID }), nil
}

func (m *Memory) volumes(want func(Volume) bool) []Volume {
	out := []Volume{}
	for _, v := range m.data.Volumes {
		if want(v) {
			out = append(out, m.held(v))
		}
	}
	sortVolumes(out)
	return out
}

// changeVolume runs change on a volume in the state from that no other sandbox
// than sandboxID has.
func (m *Memory) changeVolume(id, from, sandboxID string, change func(*Volume) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.Volumes, func(v Volume) bool { return v.ID == id })
	if i < 0 || m.data.Volumes[i].State != from {
		return ErrNotFound
	}
	v := m.held(m.data.Volumes[i])
	if v.SandboxID != "" && v.SandboxID != sandboxID {
		return ErrVolumeInUse
	}
	if err := change(&v); err != nil {
		return err
	}
	v.UpdatedAt = time.Now().UTC()
	m.data.Volumes[i] = v
	return m.persist()
}

func (m *Memory) SetVolumeState(ctx context.Context, id, from, to string) error {
	return m.changeVolume(id, from, "", func(v *Volume) error {
		v.State = to
		return nil
	})
}

func (m *Memory) ResizeVolume(ctx context.Context, id string, sizeMiB int) error {
	return m.changeVolume(id, "ready", "", func(v *Volume) error {
		if o := m.owner(v.OwnerID); o != nil {
			if err := o.Limits.checkVolume(int64(sizeMiB-v.SizeMiB)<<20, m.useOfOwner(o.ID).storage()); err != nil {
				return err
			}
		}
		v.SizeMiB = sizeMiB
		return nil
	})
}

func (m *Memory) AcquireVolume(ctx context.Context, id, sandboxID string) error {
	return m.changeVolume(id, "ready", sandboxID, func(v *Volume) error {
		v.SandboxID = sandboxID
		return nil
	})
}

func (m *Memory) DeleteVolume(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.data.Volumes)
	m.data.Volumes = slices.DeleteFunc(m.data.Volumes, func(v Volume) bool { return v.ID == id })
	if len(m.data.Volumes) == n {
		return ErrNotFound
	}
	return m.persist()
}

// ---- SQL ----

// volumesSchema is migration 34.
func volumesSchema(pg bool) string {
	at, missing := "INTEGER", ""
	if pg {
		at, missing = "TIMESTAMPTZ", "IF NOT EXISTS "
	}
	return `
CREATE TABLE IF NOT EXISTS volumes (
    id          TEXT PRIMARY KEY,
    owner_id    TEXT NOT NULL,
    name        TEXT NOT NULL,
    api_key_id  TEXT NOT NULL DEFAULT '',
    node_id     TEXT NOT NULL,
    size_mib    INTEGER NOT NULL,
    state       TEXT NOT NULL,
    sandbox_id  TEXT NOT NULL DEFAULT '',
    created_at  ` + at + ` NOT NULL,
    updated_at  ` + at + ` NOT NULL,
    UNIQUE (owner_id, name)
);
ALTER TABLE sandboxes ADD COLUMN ` + missing + `volumes TEXT NOT NULL DEFAULT '';
`
}

const (
	insertVolume = "INSERT INTO volumes (id, owner_id, name, api_key_id, node_id, size_mib, state, sandbox_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	// volumeHeld is true for a volume that a live sandbox has.
	volumeHeld = "EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = volumes.sandbox_id AND s.deleted_at IS NULL AND s.state <> 'lost')"
	volumeCols = "id, owner_id, name, api_key_id, node_id, size_mib, state, CASE WHEN " + volumeHeld + " THEN sandbox_id ELSE '' END, created_at, updated_at"
)

func (s *SQL) volumeArgs(v Volume) []any {
	return []any{v.ID, v.OwnerID, v.Name, v.APIKeyID, v.NodeID, v.SizeMiB, v.State, v.SandboxID, s.timeArg(v.CreatedAt), s.timeArg(v.UpdatedAt)}
}

func scanVolume(sc interface{ Scan(...any) error }) (Volume, error) {
	var v Volume
	var created, updated any
	err := sc.Scan(&v.ID, &v.OwnerID, &v.Name, &v.APIKeyID, &v.NodeID, &v.SizeMiB, &v.State, &v.SandboxID, &created, &updated)
	v.CreatedAt, v.UpdatedAt = scanTime(created), scanTime(updated)
	return v, err
}

func (s *SQL) CreateVolume(ctx context.Context, v Volume, limit int) error {
	v.SandboxID, v.UpdatedAt = "", time.Now().UTC()
	if v.CreatedAt.IsZero() {
		v.CreatedAt = v.UpdatedAt
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, ownerLock(v.OwnerID)); err != nil {
			return err
		}
		var owned, same int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*), COALESCE(SUM(CASE WHEN name = ? THEN 1 ELSE 0 END), 0) FROM volumes WHERE owner_id = ?"),
			v.Name, v.OwnerID).Scan(&owned, &same); err != nil {
			return err
		}
		if same > 0 {
			return ErrConflict
		}
		if limit > 0 && owned >= limit {
			return ErrTooManyVolumes
		}
		o, err := s.decided(ctx, tx, v.OwnerID)
		if err != nil {
			return err
		}
		if err := o.checkSuspended(); err != nil {
			return err
		}
		if err := s.checkVolumeTx(ctx, tx, o, v.SizeMiB); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.rebind(insertVolume), s.volumeArgs(v)...)
		if isUniqueErr(err) {
			return ErrConflict
		}
		return err
	})
}

// checkVolumeTx refuses moreMiB for the volumes of o, which may be nil. The caller
// holds the lock of the owner.
func (s *SQL) checkVolumeTx(ctx context.Context, tx *sql.Tx, o *Owner, moreMiB int) error {
	if o == nil {
		return nil
	}
	return s.checkStorageTx(ctx, tx, o.ID, o.Limits, func(l OwnerLimits, u OwnerUse) error { return l.checkVolume(int64(moreMiB)<<20, u.storage()) })
}

func (s *SQL) GetVolume(ctx context.Context, ownerID, ref string) (Volume, error) {
	l, err := s.volumes(ctx, " WHERE owner_id = ? AND (id = ? OR name = ?)", ownerID, ref, ref)
	if err != nil {
		return Volume{}, err
	}
	return pickVolume(l, ref)
}

func (s *SQL) ListVolumes(ctx context.Context, ownerID string) ([]Volume, error) {
	if ownerID == "" {
		return s.volumes(ctx, "")
	}
	return s.volumes(ctx, " WHERE owner_id = ?", ownerID)
}

func (s *SQL) volumes(ctx context.Context, where string, args ...any) ([]Volume, error) {
	rows, err := s.query(ctx, "SELECT "+volumeCols+" FROM volumes"+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Volume{}
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, fmt.Errorf("store: volumes: %w", err)
		}
		out = append(out, v)
	}
	sortVolumes(out)
	return out, rows.Err()
}

// changeVolume runs change in a transaction in which the volume is in the state
// from and no other sandbox than sandboxID has it.
func (s *SQL) changeVolume(ctx context.Context, id, from, sandboxID string, change func(tx *sql.Tx, v Volume, now any) error) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		// The look at the sandbox and the write have to be one: two sandboxes may
		// ask for it at once.
		if err := s.txLock(ctx, tx, "volume/"+id); err != nil {
			return err
		}
		v, err := scanVolume(tx.QueryRowContext(ctx, s.rebind("SELECT "+volumeCols+" FROM volumes WHERE id = ? AND state = ?"), id, from))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case v.SandboxID != "" && v.SandboxID != sandboxID:
			return ErrVolumeInUse
		}
		return change(tx, v, s.timeArg(time.Now().UTC()))
	})
}

func (s *SQL) SetVolumeState(ctx context.Context, id, from, to string) error {
	return s.changeVolume(ctx, id, from, "", func(tx *sql.Tx, _ Volume, now any) error {
		return affected(tx.ExecContext(ctx, s.rebind("UPDATE volumes SET state = ?, sandbox_id = '', updated_at = ? WHERE id = ?"), to, now, id))
	})
}

func (s *SQL) ResizeVolume(ctx context.Context, id string, sizeMiB int) error {
	return s.changeVolume(ctx, id, "ready", "", func(tx *sql.Tx, v Volume, now any) error {
		if err := s.txLock(ctx, tx, ownerLock(v.OwnerID)); err != nil {
			return err
		}
		o, err := s.decided(ctx, tx, v.OwnerID)
		if err != nil {
			return err
		}
		if err := s.checkVolumeTx(ctx, tx, o, sizeMiB-v.SizeMiB); err != nil {
			return err
		}
		return affected(tx.ExecContext(ctx, s.rebind("UPDATE volumes SET size_mib = ?, sandbox_id = '', updated_at = ? WHERE id = ?"), sizeMiB, now, id))
	})
}

func (s *SQL) AcquireVolume(ctx context.Context, id, sandboxID string) error {
	return s.changeVolume(ctx, id, "ready", sandboxID, func(tx *sql.Tx, _ Volume, now any) error {
		return affected(tx.ExecContext(ctx, s.rebind("UPDATE volumes SET sandbox_id = ?, updated_at = ? WHERE id = ?"), sandboxID, now, id))
	})
}

func (s *SQL) DeleteVolume(ctx context.Context, id string) error {
	return affected(s.exec(ctx, "DELETE FROM volumes WHERE id = ?", id))
}

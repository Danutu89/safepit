package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// HostServiceStore is a part of Store: the sockets of the servers that sandboxes
// may use.
type HostServiceStore interface {
	// PutHostService adds a service or replaces the one of that name, which keeps
	// its CreatedAt. It returns the service as it was written, and whether it is
	// new. UpdatedAt is when that was (zero = now).
	PutHostService(ctx context.Context, h proto.HostService) (proto.HostService, bool, error)
	// DeleteHostService returns ErrNotFound if there is none of that name.
	DeleteHostService(ctx context.Context, name string) error
	// ListHostServices returns them all by name, with a number that goes up with
	// every change. What is read together with a number is never older than it.
	ListHostServices(ctx context.Context) ([]proto.HostService, int64, error)
}

func cloneService(h proto.HostService) proto.HostService {
	h.Owners = append([]string{}, h.Owners...)
	return h
}

func (m *Memory) PutHostService(ctx context.Context, h proto.HostService) (proto.HostService, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h = cloneService(h)
	if h.UpdatedAt.IsZero() {
		h.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	h.CreatedAt = h.UpdatedAt
	i, found := slices.BinarySearchFunc(m.data.HostServices, h.Name, func(a proto.HostService, name string) int { return strings.Compare(a.Name, name) })
	if found {
		h.CreatedAt = m.data.HostServices[i].CreatedAt
		m.data.HostServices[i] = h
	} else {
		m.data.HostServices = slices.Insert(m.data.HostServices, i, h)
	}
	m.data.HostServicesRev++
	return cloneService(h), !found, m.persist()
}

func (m *Memory) DeleteHostService(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.HostServices, func(h proto.HostService) bool { return h.Name == name })
	if i < 0 {
		return ErrNotFound
	}
	m.data.HostServices = slices.Delete(m.data.HostServices, i, i+1)
	m.data.HostServicesRev++
	return m.persist()
}

func (m *Memory) ListHostServices(ctx context.Context) ([]proto.HostService, int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]proto.HostService, len(m.data.HostServices))
	for i, h := range m.data.HostServices {
		out[i] = cloneService(h)
	}
	return out, m.data.HostServicesRev, nil
}

// ---- SQL ----

// hostServicesSchema is migration 35.
func hostServicesSchema(pg bool) string {
	at, add := "INTEGER", "ADD COLUMN"
	if pg {
		at, add = "TIMESTAMPTZ", "ADD COLUMN IF NOT EXISTS"
	}
	return `
CREATE TABLE IF NOT EXISTS host_services (
    name       TEXT PRIMARY KEY,
    socket     TEXT NOT NULL,
    owners     TEXT NOT NULL,
    max_conns       INTEGER NOT NULL DEFAULT 0,
    max_owner_conns INTEGER NOT NULL DEFAULT 0,
    created_at ` + at + ` NOT NULL,
    updated_at ` + at + ` NOT NULL
);
ALTER TABLE sandboxes ` + add + ` services TEXT NOT NULL DEFAULT '';
`
}

// hostServicesRev is the setting with the number of ListHostServices.
const hostServicesRev = "host_services_rev"

// raiseServicesRev comes last in a transaction. The row stays locked until the
// commit, so whoever reads the new number reads the change too.
func (s *SQL) raiseServicesRev(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT (key) DO UPDATE SET value = CAST(CAST(settings.value AS BIGINT) + 1 AS TEXT)`), hostServicesRev)
	return err
}

const upsertHostService = `INSERT INTO host_services (name, socket, owners, max_conns, max_owner_conns, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (name) DO UPDATE SET socket = excluded.socket, owners = excluded.owners, max_conns = excluded.max_conns, max_owner_conns = excluded.max_owner_conns, updated_at = excluded.updated_at`

func (s *SQL) hostServiceArgs(h proto.HostService) ([]any, error) {
	owners, err := json.Marshal(append([]string{}, h.Owners...))
	return []any{h.Name, h.Socket, string(owners), h.MaxConnections, h.MaxConnectionsPerOwner, s.timeArg(h.CreatedAt), s.timeArg(h.UpdatedAt)}, err
}

func (s *SQL) PutHostService(ctx context.Context, h proto.HostService) (proto.HostService, bool, error) {
	h = cloneService(h)
	if h.UpdatedAt.IsZero() {
		h.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	isNew := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, hostServicesRev); err != nil {
			return err
		}
		var created any
		err := tx.QueryRowContext(ctx, s.rebind("SELECT created_at FROM host_services WHERE name = ?"), h.Name).Scan(&created)
		isNew = errors.Is(err, sql.ErrNoRows)
		if err != nil && !isNew {
			return err
		}
		h.CreatedAt = h.UpdatedAt
		if !isNew {
			h.CreatedAt = scanTime(created)
		}
		args, err := s.hostServiceArgs(h)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind(upsertHostService), args...); err != nil {
			return err
		}
		return s.raiseServicesRev(ctx, tx)
	})
	return h, isNew, err
}

func (s *SQL) DeleteHostService(ctx context.Context, name string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, hostServicesRev); err != nil {
			return err
		}
		if err := affected(tx.ExecContext(ctx, s.rebind("DELETE FROM host_services WHERE name = ?"), name)); err != nil {
			return err
		}
		return s.raiseServicesRev(ctx, tx)
	})
}

func (s *SQL) ListHostServices(ctx context.Context) ([]proto.HostService, int64, error) {
	var rev int64
	err := s.queryRow(ctx, "SELECT CAST(value AS BIGINT) FROM settings WHERE key = ?", hostServicesRev).Scan(&rev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}
	// Read after the number, so they are at least as new.
	rows, err := s.query(ctx, "SELECT name, socket, owners, max_conns, max_owner_conns, created_at, updated_at FROM host_services")
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []proto.HostService{}
	for rows.Next() {
		var h proto.HostService
		var owners string
		var created, updated any
		if err := rows.Scan(&h.Name, &h.Socket, &owners, &h.MaxConnections, &h.MaxConnectionsPerOwner, &created, &updated); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal([]byte(owners), &h.Owners); err != nil {
			return nil, 0, err
		}
		h.CreatedAt, h.UpdatedAt = scanTime(created), scanTime(updated)
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b proto.HostService) int { return strings.Compare(a.Name, b.Name) })
	return out, rev, rows.Err()
}

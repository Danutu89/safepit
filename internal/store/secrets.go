package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// Secret is a value an owner keeps under a name, for the egress proxy to send
// where it says. API keys with a policy are given it by its name.
type Secret struct {
	OwnerID string `json:"owner_id"`
	Name    string `json:"name"`
	// Domain and Header are where one without a Config goes, from before
	// migration 12. With a Config they only repeat its first destination.
	Domain string `json:"domain"`
	Header string `json:"header"`
	// Config is JSON that who calls the store writes and checks.
	Config string `json:"config,omitempty"`
	// Value is encrypted by who calls the store, which never sees it in clear.
	Value string `json:"value"`
	// Version goes up with every write; the first is 1. Only the store sets it.
	Version   int64     `json:"version,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (m *Memory) PutSecret(ctx context.Context, sec Secret) error {
	_, err := m.WriteSecret(ctx, sec, nil)
	return err
}

func (m *Memory) WriteSecret(ctx context.Context, sec Secret, want *int64) (Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sec.UpdatedAt.IsZero() {
		sec.UpdatedAt = time.Now().UTC()
	}
	sec.UpdatedAt = sec.UpdatedAt.Truncate(time.Microsecond) // as Postgres keeps it
	sec.CreatedAt = sec.UpdatedAt
	i := slices.IndexFunc(m.data.Secrets, func(o Secret) bool { return o.OwnerID == sec.OwnerID && o.Name == sec.Name })
	var have int64
	if i >= 0 {
		have = max(m.data.Secrets[i].Version, 1) // a file from before versions
	}
	if want != nil && *want != have {
		return Secret{}, ErrConflict
	}
	sec.Version = have + 1
	if i < 0 {
		m.data.Secrets = append(m.data.Secrets, sec)
	} else {
		sec.CreatedAt = m.data.Secrets[i].CreatedAt
		m.data.Secrets[i] = sec
	}
	m.secretWritten(sec.OwnerID, sec.Name)
	return sec, m.persist()
}

func (m *Memory) ListSecrets(ctx context.Context, ownerID string) ([]Secret, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Secret{}
	for _, sec := range m.data.Secrets {
		if ownerID == "" || sec.OwnerID == ownerID {
			sec.Version = max(sec.Version, 1)
			out = append(out, sec)
		}
	}
	sortSecrets(out)
	return out, nil
}

func (m *Memory) DeleteSecret(ctx context.Context, ownerID, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.data.Secrets)
	m.data.Secrets = slices.DeleteFunc(m.data.Secrets, func(o Secret) bool { return o.OwnerID == ownerID && o.Name == name })
	if len(m.data.Secrets) == n {
		return ErrNotFound
	}
	m.secretWritten(ownerID, name)
	return m.persist()
}

// sortSecrets orders them the same on every store: what a database makes of
// upper and lower case depends on its collation.
func sortSecrets(l []Secret) {
	slices.SortFunc(l, func(a, b Secret) int {
		return cmp.Or(cmp.Compare(a.OwnerID, b.OwnerID), cmp.Compare(a.Name, b.Name))
	})
}

// secretsSchema is migration 11.
func secretsSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `
CREATE TABLE IF NOT EXISTS secrets (
    owner_id    TEXT NOT NULL,
    name        TEXT NOT NULL,
    domain      TEXT NOT NULL,
    header      TEXT NOT NULL,
    value       TEXT NOT NULL,
    created_at  ` + at + ` NOT NULL,
    updated_at  ` + at + ` NOT NULL,
    PRIMARY KEY (owner_id, name)
);
`
}

func (s *SQL) PutSecret(ctx context.Context, sec Secret) error {
	_, err := s.WriteSecret(ctx, sec, nil)
	return err
}

func (s *SQL) WriteSecret(ctx context.Context, sec Secret, want *int64) (Secret, error) {
	if sec.UpdatedAt.IsZero() {
		sec.UpdatedAt = time.Now().UTC()
	}
	sec.UpdatedAt = sec.UpdatedAt.Truncate(time.Microsecond) // as Postgres keeps it
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, secretLock(sec.OwnerID, sec.Name)); err != nil {
			return err
		}
		var have int64
		created := any(s.timeArg(sec.UpdatedAt))
		err := tx.QueryRowContext(ctx, s.rebind("SELECT version, created_at FROM secrets WHERE owner_id = ? AND name = ?"), sec.OwnerID, sec.Name).Scan(&have, &created)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if want != nil && *want != have {
			return ErrConflict
		}
		sec.Version, sec.CreatedAt = have+1, scanTime(created)
		_, err = tx.ExecContext(ctx, s.rebind(insertSecret+` ON CONFLICT (owner_id, name) DO UPDATE SET
			domain = excluded.domain, header = excluded.header, config = excluded.config, value = excluded.value, version = excluded.version, updated_at = excluded.updated_at`), s.secretArgs(sec)...)
		if err != nil {
			return err
		}
		return s.secretWritten(ctx, tx, sec.OwnerID, sec.Name)
	})
	if err != nil {
		return Secret{}, err
	}
	return sec, nil
}

const insertSecret = "INSERT INTO secrets (owner_id, name, domain, header, config, value, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"

func (s *SQL) secretArgs(sec Secret) []any {
	return []any{sec.OwnerID, sec.Name, sec.Domain, sec.Header, sec.Config, sec.Value, max(sec.Version, 1), s.timeArg(sec.CreatedAt), s.timeArg(sec.UpdatedAt)}
}

func (s *SQL) ListSecrets(ctx context.Context, ownerID string) ([]Secret, error) {
	q, args := "SELECT owner_id, name, domain, header, config, value, version, created_at, updated_at FROM secrets", []any(nil)
	if ownerID != "" {
		q, args = q+" WHERE owner_id = ?", []any{ownerID}
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Secret{}
	for rows.Next() {
		var sec Secret
		var created, updated any
		if err := rows.Scan(&sec.OwnerID, &sec.Name, &sec.Domain, &sec.Header, &sec.Config, &sec.Value, &sec.Version, &created, &updated); err != nil {
			return nil, err
		}
		sec.CreatedAt, sec.UpdatedAt = scanTime(created), scanTime(updated)
		out = append(out, sec)
	}
	sortSecrets(out)
	return out, rows.Err()
}

func (s *SQL) DeleteSecret(ctx context.Context, ownerID, name string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, secretLock(ownerID, name)); err != nil {
			return err
		}
		if err := affected(tx.ExecContext(ctx, s.rebind("DELETE FROM secrets WHERE owner_id = ? AND name = ?"), ownerID, name)); err != nil {
			return err
		}
		return s.secretWritten(ctx, tx, ownerID, name)
	})
}

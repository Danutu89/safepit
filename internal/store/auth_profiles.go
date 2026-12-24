package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// AuthProfile is the session of a coding agent its owner logged in to.
type AuthProfile struct {
	OwnerID string `json:"owner_id"`
	Agent   string `json:"agent"`
	// Blob is encrypted by who calls the store, which never sees it in clear.
	Blob string `json:"blob,omitempty"`
	// LeaseSandboxID is the sandbox that has it to itself, "" for none.
	LeaseSandboxID string    `json:"lease_sandbox_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// authProfile returns where the profile is, or -1. The caller holds m.mu.
func (m *Memory) authProfile(ownerID, agent string) int {
	return slices.IndexFunc(m.data.AuthProfiles, func(p AuthProfile) bool { return p.OwnerID == ownerID && p.Agent == agent })
}

// leased reports whether a live sandbox other than except has p.
func (m *Memory) leased(p AuthProfile, except string) bool {
	if p.LeaseSandboxID == "" || p.LeaseSandboxID == except {
		return false
	}
	sb, ok := m.data.Sandboxes[p.LeaseSandboxID]
	return ok && sb.DeletedAt == nil && sb.State != "lost"
}

func (m *Memory) PutAuthProfile(ctx context.Context, p AuthProfile) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	p.CreatedAt, p.LeaseSandboxID = p.UpdatedAt, ""
	if i := m.authProfile(p.OwnerID, p.Agent); i < 0 {
		m.data.AuthProfiles = append(m.data.AuthProfiles, p)
	} else {
		p.CreatedAt = m.data.AuthProfiles[i].CreatedAt
		m.data.AuthProfiles[i] = p
	}
	return m.persist()
}

func (m *Memory) GetAuthProfile(ctx context.Context, ownerID, agent string) (AuthProfile, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	i := m.authProfile(ownerID, agent)
	if i < 0 {
		return AuthProfile{}, ErrNotFound
	}
	return m.data.AuthProfiles[i], nil
}

func (m *Memory) ListAuthProfiles(ctx context.Context, ownerID string) ([]AuthProfile, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []AuthProfile{}
	for _, p := range m.data.AuthProfiles {
		if p.OwnerID == ownerID {
			p.Blob = ""
			out = append(out, p)
		}
	}
	sortAuthProfiles(out)
	return out, nil
}

func (m *Memory) DeleteAuthProfile(ctx context.Context, ownerID, agent string, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.authProfile(ownerID, agent)
	if i < 0 {
		return ErrNotFound
	}
	if !force && m.leased(m.data.AuthProfiles[i], "") {
		return ErrConflict
	}
	m.data.AuthProfiles = slices.Delete(m.data.AuthProfiles, i, i+1)
	return m.persist()
}

func (m *Memory) AcquireAuthLease(ctx context.Context, ownerID, agent, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.authProfile(ownerID, agent)
	if i < 0 {
		return ErrNotFound
	}
	if m.leased(m.data.AuthProfiles[i], sandboxID) {
		return ErrConflict
	}
	m.data.AuthProfiles[i].LeaseSandboxID = sandboxID
	return m.persist()
}

func (m *Memory) ReplaceAuthBlob(ctx context.Context, ownerID, agent, old, blob string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.authProfile(ownerID, agent)
	if i < 0 {
		return ErrNotFound
	}
	p := &m.data.AuthProfiles[i]
	if p.Blob != old {
		return ErrConflict
	}
	p.Blob, p.UpdatedAt = blob, at
	return m.persist()
}

func sortAuthProfiles(l []AuthProfile) {
	slices.SortFunc(l, func(a, b AuthProfile) int { return cmp.Compare(a.Agent, b.Agent) })
}

// authProfilesSchema is the table of migration 14.
func authProfilesSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `
CREATE TABLE IF NOT EXISTS auth_profiles (
    owner_id          TEXT NOT NULL,
    agent             TEXT NOT NULL,
    blob_enc          TEXT NOT NULL,
    lease_sandbox_id  TEXT NOT NULL DEFAULT '',
    created_at        ` + at + ` NOT NULL,
    updated_at        ` + at + ` NOT NULL,
    PRIMARY KEY (owner_id, agent)
);
`
}

const (
	insertAuthProfile = "INSERT INTO auth_profiles (owner_id, agent, blob_enc, lease_sandbox_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)"
	// leaseHeld is true for a profile that a live sandbox has.
	leaseHeld = "EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = auth_profiles.lease_sandbox_id AND s.deleted_at IS NULL AND s.state <> 'lost')"
)

func (s *SQL) authProfileArgs(p AuthProfile) []any {
	return []any{p.OwnerID, p.Agent, p.Blob, p.LeaseSandboxID, s.timeArg(p.CreatedAt), s.timeArg(p.UpdatedAt)}
}

func (s *SQL) PutAuthProfile(ctx context.Context, p AuthProfile) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	p.CreatedAt, p.LeaseSandboxID = p.UpdatedAt, ""
	_, err := s.exec(ctx, insertAuthProfile+` ON CONFLICT (owner_id, agent) DO UPDATE SET
		blob_enc = excluded.blob_enc, lease_sandbox_id = excluded.lease_sandbox_id, updated_at = excluded.updated_at`, s.authProfileArgs(p)...)
	return err
}

func (s *SQL) GetAuthProfile(ctx context.Context, ownerID, agent string) (AuthProfile, error) {
	p := AuthProfile{OwnerID: ownerID, Agent: agent}
	var created, updated any
	err := s.queryRow(ctx, "SELECT blob_enc, lease_sandbox_id, created_at, updated_at FROM auth_profiles WHERE owner_id = ? AND agent = ?", ownerID, agent).
		Scan(&p.Blob, &p.LeaseSandboxID, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthProfile{}, ErrNotFound
	}
	if err != nil {
		return AuthProfile{}, err
	}
	p.CreatedAt, p.UpdatedAt = scanTime(created), scanTime(updated)
	return p, nil
}

func (s *SQL) ListAuthProfiles(ctx context.Context, ownerID string) ([]AuthProfile, error) {
	rows, err := s.query(ctx, "SELECT agent, lease_sandbox_id, created_at, updated_at FROM auth_profiles WHERE owner_id = ?", ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuthProfile{}
	for rows.Next() {
		p := AuthProfile{OwnerID: ownerID}
		var created, updated any
		if err := rows.Scan(&p.Agent, &p.LeaseSandboxID, &created, &updated); err != nil {
			return nil, err
		}
		p.CreatedAt, p.UpdatedAt = scanTime(created), scanTime(updated)
		out = append(out, p)
	}
	sortAuthProfiles(out)
	return out, rows.Err()
}

// changeAuthProfile runs a statement whose condition may refuse the profile:
// no row changed is ErrConflict when there is one, ErrNotFound when not. One
// at a time per profile: on Postgres a statement that waited for the row would
// check the sandboxes as they were before it waited.
func (s *SQL) changeAuthProfile(ctx context.Context, ownerID, agent, q string, args ...any) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, "auth_profile/"+ownerID+"/"+agent); err != nil {
			return err
		}
		err := affected(tx.ExecContext(ctx, s.rebind(q), args...))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var one int
		err = tx.QueryRowContext(ctx, s.rebind("SELECT 1 FROM auth_profiles WHERE owner_id = ? AND agent = ?"), ownerID, agent).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return ErrConflict
	})
}

func (s *SQL) DeleteAuthProfile(ctx context.Context, ownerID, agent string, force bool) error {
	q := "DELETE FROM auth_profiles WHERE owner_id = ? AND agent = ?"
	if !force {
		q += " AND NOT " + leaseHeld
	}
	return s.changeAuthProfile(ctx, ownerID, agent, q, ownerID, agent)
}

func (s *SQL) AcquireAuthLease(ctx context.Context, ownerID, agent, sandboxID string) error {
	return s.changeAuthProfile(ctx, ownerID, agent,
		"UPDATE auth_profiles SET lease_sandbox_id = ? WHERE owner_id = ? AND agent = ? AND (lease_sandbox_id = ? OR NOT "+leaseHeld+")",
		sandboxID, ownerID, agent, sandboxID)
}

func (s *SQL) ReplaceAuthBlob(ctx context.Context, ownerID, agent, old, blob string, at time.Time) error {
	return s.changeAuthProfile(ctx, ownerID, agent,
		"UPDATE auth_profiles SET blob_enc = ?, updated_at = ? WHERE owner_id = ? AND agent = ? AND blob_enc = ?",
		blob, s.timeArg(at), ownerID, agent, old)
}

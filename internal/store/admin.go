package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// AdminToken opens the admin API, which is for whoever runs the server. It is
// not an API key: it has a table of its own, and nothing looks for one in the
// table of the other. Only the SHA-256 of the token is kept.
type AdminToken struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Hash   string `json:"hash"`
	Prefix string `json:"prefix"` // first chars, for display
	// PrevHash is the token before the last rotation, good until PrevUntil.
	PrevHash   string     `json:"prev_hash,omitempty"`
	PrevUntil  *time.Time `json:"prev_until,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func (t AdminToken) opens(hash string, now time.Time) bool {
	return t.RevokedAt == nil && hash != "" &&
		(t.Hash == hash || t.PrevHash == hash && t.PrevUntil != nil && now.Before(*t.PrevUntil))
}

// AdminStore is what the admin API needs beside the rest.
type AdminStore interface {
	// CreateAdminToken returns ErrConflict for an ID or a Hash that is there.
	CreateAdminToken(ctx context.Context, t AdminToken) error
	// LookupAdminToken finds the one that hash opens at now, or ErrNotFound.
	LookupAdminToken(ctx context.Context, hash string, now time.Time) (AdminToken, error)
	// GetAdminToken and ListAdminTokens return revoked ones too, the oldest
	// first.
	GetAdminToken(ctx context.Context, id string) (AdminToken, error)
	ListAdminTokens(ctx context.Context) ([]AdminToken, error)
	// RotateAdminToken gives it a new Hash and Prefix; the one it had is good
	// until then. ErrNotFound for one that is revoked.
	RotateAdminToken(ctx context.Context, id, hash, prefix string, until time.Time) error
	// RevokeAdminToken keeps the first time; ErrNotFound if there is none.
	RevokeAdminToken(ctx context.Context, id string, at time.Time) error
	TouchAdminToken(ctx context.Context, id string, at time.Time) error

	// ListOwnerAPIKeys is ListAPIKeys for one owner.
	ListOwnerAPIKeys(ctx context.Context, ownerID string) ([]APIKey, error)
	// UpdateAPIKey changes the name and the policy of a key, each unless it is
	// nil. ErrNotFound for one that isn't there, ErrConflict for a revoked one.
	UpdateAPIKey(ctx context.Context, id string, name, policy *string) (APIKey, error)
	// TouchAPIKey notes that a client used a key, unless a use after since is
	// on record already.
	TouchAPIKey(ctx context.Context, id, client string, at, since time.Time) error
	// SetNodeCordoned is the only one that changes Cordoned: what else writes
	// a node leaves it as it is.
	SetNodeCordoned(ctx context.Context, id string, cordoned bool) error
	// SetNodeLabels replaces the labels of a node. ErrNodeOfAnother: it is one of
	// an owner, which has none.
	SetNodeLabels(ctx context.Context, id string, l proto.NodeLabels) error
	// SwapNodeSleep is the only one that changes Sleep, and only from old: false
	// when it is another one by now, or there is no such node.
	SwapNodeSleep(ctx context.Context, id, old, sleep string) (bool, error)
}

// ---- memory ----

func (m *Memory) CreateAdminToken(ctx context.Context, t AdminToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.ContainsFunc(m.data.AdminTokens, func(o AdminToken) bool { return o.ID == t.ID || o.Hash == t.Hash }) {
		return ErrConflict
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	m.data.AdminTokens = append(m.data.AdminTokens, t)
	return m.persist()
}

func (m *Memory) LookupAdminToken(ctx context.Context, hash string, now time.Time) (AdminToken, error) {
	return m.findAdminToken(func(t AdminToken) bool { return t.opens(hash, now) })
}

func (m *Memory) GetAdminToken(ctx context.Context, id string) (AdminToken, error) {
	return m.findAdminToken(func(t AdminToken) bool { return t.ID == id })
}

func (m *Memory) findAdminToken(is func(AdminToken) bool) (AdminToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if i := slices.IndexFunc(m.data.AdminTokens, is); i >= 0 {
		return m.data.AdminTokens[i], nil
	}
	return AdminToken{}, ErrNotFound
}

func (m *Memory) ListAdminTokens(ctx context.Context) ([]AdminToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := append([]AdminToken{}, m.data.AdminTokens...)
	slices.SortStableFunc(out, func(a, b AdminToken) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

func (m *Memory) changeAdminToken(id string, change func(*AdminToken) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.AdminTokens, func(t AdminToken) bool { return t.ID == id })
	if i < 0 {
		return ErrNotFound
	}
	if err := change(&m.data.AdminTokens[i]); err != nil {
		return err
	}
	return m.persist()
}

func (m *Memory) RotateAdminToken(ctx context.Context, id, hash, prefix string, until time.Time) error {
	return m.changeAdminToken(id, func(t *AdminToken) error {
		if t.RevokedAt != nil {
			return ErrNotFound
		}
		until = until.UTC()
		t.PrevHash, t.PrevUntil, t.Hash, t.Prefix = t.Hash, &until, hash, prefix
		return nil
	})
}

func (m *Memory) RevokeAdminToken(ctx context.Context, id string, at time.Time) error {
	return m.changeAdminToken(id, func(t *AdminToken) error {
		if at = at.UTC(); t.RevokedAt == nil {
			t.RevokedAt = &at
		}
		return nil
	})
}

func (m *Memory) TouchAdminToken(ctx context.Context, id string, at time.Time) error {
	return m.changeAdminToken(id, func(t *AdminToken) error {
		at = at.UTC()
		t.LastUsedAt = &at
		return nil
	})
}

func (m *Memory) ListOwnerAPIKeys(ctx context.Context, ownerID string) ([]APIKey, error) {
	all, err := m.ListAPIKeys(ctx)
	return slices.DeleteFunc(all, func(k APIKey) bool { return k.OwnerID != ownerID }), err
}

func (m *Memory) UpdateAPIKey(ctx context.Context, id string, name, policy *string) (APIKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, k := range m.data.APIKeys {
		if k.ID != id {
			continue
		}
		if k.RevokedAt != nil {
			return APIKey{}, ErrConflict
		}
		if name != nil {
			k.Name = *name
		}
		if policy != nil {
			k.Policy = *policy
		}
		m.data.APIKeys[h] = k
		return k, m.persist()
	}
	return APIKey{}, ErrNotFound
}

func (m *Memory) TouchAPIKey(ctx context.Context, id, client string, at, since time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, k := range m.data.APIKeys {
		if k.ID != id {
			continue
		}
		if k.LastUsedAt != nil && k.LastUsedAt.After(since) {
			return nil
		}
		at = at.UTC()
		k.LastUsedAt, k.LastClient = &at, client
		m.data.APIKeys[h] = k
		return m.persist()
	}
	return nil
}

func (m *Memory) SetNodeCordoned(ctx context.Context, id string, cordoned bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.data.Nodes[id]
	if !ok {
		return ErrNotFound
	}
	n.Cordoned = cordoned
	m.data.Nodes[id] = n
	return m.persist()
}

func (m *Memory) SwapNodeSleep(ctx context.Context, id, old, sleep string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.data.Nodes[id]
	if !ok || n.Sleep != old {
		return false, nil
	}
	n.Sleep = sleep
	m.data.Nodes[id] = n
	return true, m.persist()
}

// ---- SQL ----

// adminSchema is migration 22.
func adminSchema(pg bool) string {
	at, column, no := "INTEGER", "ADD COLUMN", "INTEGER NOT NULL DEFAULT 0"
	if pg {
		at, column, no = "TIMESTAMPTZ", "ADD COLUMN IF NOT EXISTS", "BOOLEAN NOT NULL DEFAULT false"
	}
	return `
CREATE TABLE IF NOT EXISTS admin_tokens (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    hash         TEXT NOT NULL UNIQUE,
    prefix       TEXT NOT NULL,
    prev_hash    TEXT NOT NULL DEFAULT '',
    prev_until   ` + at + `,
    created_at   ` + at + ` NOT NULL,
    last_used_at ` + at + `,
    revoked_at   ` + at + `
);
ALTER TABLE nodes ` + column + ` cordoned ` + no + `;
ALTER TABLE secrets ` + column + ` version BIGINT NOT NULL DEFAULT 1;
`
}

// keyUseSchema is what LastUsedAt and LastClient are kept in.
func keyUseSchema(pg bool) string {
	column, at := "ADD COLUMN", "INTEGER"
	if pg {
		column, at = "ADD COLUMN IF NOT EXISTS", "TIMESTAMPTZ"
	}
	return `
ALTER TABLE api_keys ` + column + ` last_used_at ` + at + `;
ALTER TABLE api_keys ` + column + ` last_client TEXT NOT NULL DEFAULT '';
`
}

const (
	adminTokenCols   = "id, name, hash, prefix, prev_hash, prev_until, created_at, last_used_at, revoked_at"
	insertAdminToken = "INSERT INTO admin_tokens (" + adminTokenCols + ") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"
)

func (s *SQL) adminTokenArgs(t AdminToken) []any {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	return []any{t.ID, t.Name, t.Hash, t.Prefix, t.PrevHash, s.timePtr(t.PrevUntil), s.timeArg(t.CreatedAt), s.timePtr(t.LastUsedAt), s.timePtr(t.RevokedAt)}
}

func (s *SQL) CreateAdminToken(ctx context.Context, t AdminToken) error {
	_, err := s.exec(ctx, insertAdminToken, s.adminTokenArgs(t)...)
	if isUniqueErr(err) {
		return ErrConflict
	}
	return err
}

func (s *SQL) adminTokens(ctx context.Context, where string, args ...any) ([]AdminToken, error) {
	rows, err := s.query(ctx, "SELECT "+adminTokenCols+" FROM admin_tokens"+where+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminToken{}
	for rows.Next() {
		var t AdminToken
		var until, created, used, revoked any
		if err := rows.Scan(&t.ID, &t.Name, &t.Hash, &t.Prefix, &t.PrevHash, &until, &created, &used, &revoked); err != nil {
			return nil, err
		}
		t.PrevUntil, t.CreatedAt, t.LastUsedAt, t.RevokedAt = scanTimePtr(until), scanTime(created), scanTimePtr(used), scanTimePtr(revoked)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *SQL) adminToken(ctx context.Context, where string, args ...any) (AdminToken, error) {
	l, err := s.adminTokens(ctx, where, args...)
	if err == nil && len(l) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return AdminToken{}, err
	}
	return l[0], nil
}

func (s *SQL) LookupAdminToken(ctx context.Context, hash string, now time.Time) (AdminToken, error) {
	t, err := s.adminToken(ctx, " WHERE hash = ? OR prev_hash = ?", hash, hash)
	if err == nil && !t.opens(hash, now) {
		err = ErrNotFound
	}
	if err != nil {
		return AdminToken{}, err
	}
	return t, nil
}

func (s *SQL) GetAdminToken(ctx context.Context, id string) (AdminToken, error) {
	return s.adminToken(ctx, " WHERE id = ?", id)
}

func (s *SQL) ListAdminTokens(ctx context.Context) ([]AdminToken, error) {
	return s.adminTokens(ctx, "")
}

func (s *SQL) RotateAdminToken(ctx context.Context, id, hash, prefix string, until time.Time) error {
	return affected(s.exec(ctx, "UPDATE admin_tokens SET prev_hash = hash, prev_until = ?, hash = ?, prefix = ? WHERE id = ? AND revoked_at IS NULL",
		s.timeArg(until), hash, prefix, id))
}

func (s *SQL) RevokeAdminToken(ctx context.Context, id string, at time.Time) error {
	return affected(s.exec(ctx, "UPDATE admin_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", s.timeArg(at), id))
}

func (s *SQL) TouchAdminToken(ctx context.Context, id string, at time.Time) error {
	return affected(s.exec(ctx, "UPDATE admin_tokens SET last_used_at = ? WHERE id = ?", s.timeArg(at), id))
}

func (s *SQL) ListOwnerAPIKeys(ctx context.Context, ownerID string) ([]APIKey, error) {
	return s.apiKeys(ctx, " WHERE owner_id = ?", ownerID)
}

func (s *SQL) TouchAPIKey(ctx context.Context, id, client string, at, since time.Time) error {
	_, err := s.exec(ctx, "UPDATE api_keys SET last_used_at = ?, last_client = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at <= ?)",
		s.timeArg(at), client, id, s.timeArg(since))
	return err
}

func (s *SQL) UpdateAPIKey(ctx context.Context, id string, name, policy *string) (APIKey, error) {
	var k APIKey
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		// COALESCE of a parameter alone has no type on Postgres.
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE api_keys SET name = CASE WHEN ? = 1 THEN ? ELSE name END,
			policy = CASE WHEN ? = 1 THEN ? ELSE policy END WHERE id = ? AND revoked_at IS NULL`),
			given(name), orEmpty(name), given(policy), orEmpty(policy), id)
		changed := affected(res, err)
		if changed != nil && changed != ErrNotFound {
			return changed
		}
		k, err = scanAPIKey(tx.QueryRowContext(ctx, s.rebind("SELECT "+selectAPIKeyCols+" FROM api_keys WHERE id = ?"), id))
		if err == nil && changed != nil {
			err = ErrConflict // it is there, and revoked
		}
		return err
	})
	if err != nil {
		return APIKey{}, err
	}
	return k, nil
}

func given(s *string) int {
	if s == nil {
		return 0
	}
	return 1
}

func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (s *SQL) SetNodeCordoned(ctx context.Context, id string, cordoned bool) error {
	return affected(s.exec(ctx, "UPDATE nodes SET cordoned = ? WHERE id = ?", s.boolArg(cordoned), id))
}

func (s *SQL) SwapNodeSleep(ctx context.Context, id, old, sleep string) (bool, error) {
	err := affected(s.exec(ctx, "UPDATE nodes SET sleep = ? WHERE id = ? AND sleep = ?", sleep, id, old))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

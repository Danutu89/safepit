package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// Which sandboxes use which secrets, and whether each one has what the secret
// is now. Sandbox.SecretState sums it up for one sandbox, so that nobody has to
// look for it: whatever writes a secret sets it to SecretsBehind.

// SecretUse is a named secret in the egress policy of a sandbox.
type SecretUse struct {
	Name string `json:"name"`
	// Version and WrittenAt are those of the secret as the node of the sandbox
	// has it. A version alone isn't enough: a secret that is deleted and stored
	// again begins at 1. Version is 0 when the node was told that there is none,
	// and VersionUnknown when nobody knows what it has.
	Version   int64     `json:"version,omitempty"`
	WrittenAt time.Time `json:"written_at,omitzero"`
	// Error is why the sandbox can't have that version. It keeps what it had.
	Error string `json:"error,omitempty"`
}

// VersionUnknown is no version of a secret.
const VersionUnknown = -1

// Values of Sandbox.SecretState.
const (
	// SecretsUnmatched: the sandbox is from before secret uses were kept.
	SecretsUnmatched = 0
	SecretsSettled   = 1
	SecretsBehind    = 2
)

// SecretRollout is how far a secret got.
type SecretRollout struct {
	Sandboxes, Applied int
	Pending            []string
	Failed             []FailedUse
}

type FailedUse struct{ SandboxID, Error string }

// SecretUseStore is a part of Store.
type SecretUseStore interface {
	// ListSecretState returns the live sandboxes that a node has, in a
	// SecretState.
	ListSecretState(ctx context.Context, state int) ([]Sandbox, error)
	// SecretRollout is about the live sandboxes that use a secret, also one that
	// was deleted. It names at most limit of each kind, in order.
	SecretRollout(ctx context.Context, ownerID, name string, limit int) (SecretRollout, error)
	// ReconcileSecretUses finds the sandboxes that are behind although nobody
	// said so, because an older version wrote the secret, and forgets the uses
	// of sandboxes that are gone.
	ReconcileSecretUses(ctx context.Context) error
}

// secretsGoTo are the states of a sandbox in which its node takes a policy.
func secretsGoTo(state string) bool {
	return state != "creating" && state != "lost" && state != "error"
}

const secretsGoToSQL = "deleted_at IS NULL AND state NOT IN ('creating', 'lost', 'error')"

// is reports whether u is about sec, which may be the zero Secret: none.
func (u SecretUse) is(sec Secret) bool {
	return u.Version == sec.Version && (sec.Version == 0 || u.WrittenAt.Equal(sec.UpdatedAt))
}

func (r *SecretRollout) add(id string, u SecretUse, sec Secret, limit int) {
	r.Sandboxes++
	switch {
	case !u.is(sec):
		if len(r.Pending) < limit {
			r.Pending = append(r.Pending, id)
		}
	case u.Error != "":
		if len(r.Failed) < limit {
			r.Failed = append(r.Failed, FailedUse{id, u.Error})
		}
	default:
		r.Applied++
	}
}

// ---- memory ----

// secret returns the zero Secret when there is none; the caller holds mu.
func (m *Memory) secret(ownerID, name string) Secret {
	i := slices.IndexFunc(m.data.Secrets, func(o Secret) bool { return o.OwnerID == ownerID && o.Name == name })
	if i < 0 {
		return Secret{}
	}
	sec := m.data.Secrets[i]
	sec.Version = max(sec.Version, 1)
	return sec
}

// setUses notes the uses of sb and sets its state; the caller holds mu, and
// stores sb.
func (m *Memory) setUses(sb *Sandbox, uses []SecretUse) {
	sb.Uses, sb.SecretState = nil, SecretsSettled
	if len(uses) == 0 {
		delete(m.data.SecretUses, sb.ID)
		return
	}
	if m.data.SecretUses == nil {
		m.data.SecretUses = map[string][]SecretUse{}
	}
	m.data.SecretUses[sb.ID] = slices.Clone(uses)
	if m.behind(*sb) {
		sb.SecretState = SecretsBehind
	}
}

func (m *Memory) behind(sb Sandbox) bool {
	return slices.ContainsFunc(m.data.SecretUses[sb.ID], func(u SecretUse) bool { return !u.is(m.secret(sb.OwnerID, u.Name)) })
}

// secretWritten marks who uses a secret; the caller holds mu.
func (m *Memory) secretWritten(ownerID, name string) {
	for id, uses := range m.data.SecretUses {
		sb, ok := m.data.Sandboxes[id]
		if ok && sb.OwnerID == ownerID && slices.ContainsFunc(uses, func(u SecretUse) bool { return u.Name == name }) {
			sb.SecretState = SecretsBehind
			m.data.Sandboxes[id] = sb
		}
	}
}

func (m *Memory) ListSecretState(ctx context.Context, state int) ([]Sandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Sandbox{}
	for _, sb := range m.data.Sandboxes {
		if sb.DeletedAt == nil && sb.SecretState == state && secretsGoTo(sb.State) {
			out = append(out, m.withOwner(sb))
		}
	}
	slices.SortFunc(out, func(a, b Sandbox) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (m *Memory) SecretRollout(ctx context.Context, ownerID, name string, limit int) (SecretRollout, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out SecretRollout
	var ids []string
	for id := range m.data.SecretUses {
		if sb := m.data.Sandboxes[id]; sb.OwnerID == ownerID && sb.DeletedAt == nil && sb.State != "lost" && sb.State != "error" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		for _, u := range m.data.SecretUses[id] {
			if u.Name == name {
				out.add(id, u, m.secret(ownerID, name), limit)
			}
		}
	}
	return out, nil
}

func (m *Memory) ReconcileSecretUses(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for id := range m.data.SecretUses {
		sb, ok := m.data.Sandboxes[id]
		if !ok || sb.DeletedAt != nil {
			delete(m.data.SecretUses, id)
			changed = true
		} else if sb.SecretState == SecretsSettled && m.behind(sb) {
			sb.SecretState = SecretsBehind
			m.data.Sandboxes[id] = sb
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return m.persist()
}

// ---- SQL ----

// secretUsesSchema is migration 28. Sandboxes without credentials have nothing
// to be matched with.
func secretUsesSchema(pg bool) string {
	at, add := "INTEGER", "ADD COLUMN"
	if pg {
		at, add = "TIMESTAMPTZ", "ADD COLUMN IF NOT EXISTS"
	}
	return `
ALTER TABLE sandboxes ` + add + ` secret_state INTEGER NOT NULL DEFAULT 0;
UPDATE sandboxes SET secret_state = 1 WHERE deleted_at IS NOT NULL OR egress_policy NOT LIKE '%"credentials":[%';
CREATE INDEX IF NOT EXISTS sandboxes_secret_state ON sandboxes (secret_state) WHERE secret_state <> 1 AND deleted_at IS NULL;
CREATE TABLE IF NOT EXISTS secret_uses (
    sandbox_id TEXT NOT NULL,
    name       TEXT NOT NULL,
    version    BIGINT NOT NULL,
    written_at ` + at + `,
    error      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (sandbox_id, name)
)
`
}

func secretLock(ownerID, name string) string { return "secret/" + ownerID + "/" + name }

const insertSecretUse = "INSERT INTO secret_uses (sandbox_id, name, version, written_at, error) VALUES (?, ?, ?, ?, ?)"

// lockUses has whoever writes one of the secrets do it before or after tx. It
// comes before tx changes the sandbox, which they do after they have the lock.
func (s *SQL) lockUses(ctx context.Context, tx *sql.Tx, ownerID string, uses []SecretUse) error {
	names := make([]string, len(uses))
	for i, u := range uses {
		names[i] = u.Name
	}
	slices.Sort(names)
	for _, name := range names {
		if err := s.txLock(ctx, tx, secretLock(ownerID, name)); err != nil {
			return err
		}
	}
	return nil
}

// addUses writes the uses of a sandbox that has none on record, and returns its
// SecretState. The caller did lockUses.
func (s *SQL) addUses(ctx context.Context, tx *sql.Tx, id, ownerID string, uses []SecretUse) (int, error) {
	state := SecretsSettled
	for _, u := range uses {
		var sec Secret
		var updated any
		err := tx.QueryRowContext(ctx, s.rebind("SELECT version, updated_at FROM secrets WHERE owner_id = ? AND name = ?"), ownerID, u.Name).Scan(&sec.Version, &updated)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err == nil {
			sec.UpdatedAt = scanTime(updated)
		}
		if !u.is(sec) {
			state = SecretsBehind
		}
		if _, err := tx.ExecContext(ctx, s.rebind(insertSecretUse), id, u.Name, u.Version, s.useTime(u), u.Error); err != nil {
			return 0, err
		}
	}
	return state, nil
}

func (s *SQL) useTime(u SecretUse) any {
	if u.WrittenAt.IsZero() {
		return nil
	}
	return s.timeArg(u.WrittenAt)
}

func (s *SQL) SetSandboxEgress(ctx context.Context, id, policy string, uses ...SecretUse) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRowContext(ctx, s.rebind("SELECT owner_id FROM sandboxes WHERE id = ? AND deleted_at IS NULL"), id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.lockUses(ctx, tx, owner, uses); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM secret_uses WHERE sandbox_id = ?"), id); err != nil {
			return err
		}
		state, err := s.addUses(ctx, tx, id, owner, uses)
		if err != nil {
			return err
		}
		return affected(tx.ExecContext(ctx, s.rebind("UPDATE sandboxes SET egress_policy = ?, secret_state = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL"),
			policy, state, s.timeArg(time.Now().UTC()), id))
	})
}

// secretWritten marks who uses a secret, in the transaction that wrote it.
func (s *SQL) secretWritten(ctx context.Context, tx *sql.Tx, ownerID, name string) error {
	_, err := tx.ExecContext(ctx, s.rebind("UPDATE sandboxes SET secret_state = 2 WHERE "+s.byID("owner_id = ? AND deleted_at IS NULL AND EXISTS (SELECT 1 FROM secret_uses u WHERE u.sandbox_id = sandboxes.id AND u.name = ?)")), ownerID, name)
	return err
}

func (s *SQL) ListSecretState(ctx context.Context, state int) ([]Sandbox, error) {
	return s.sandboxes(ctx, "SELECT "+selectSandboxCols+" FROM sandboxes WHERE secret_state = ? AND secret_state <> 1 AND "+secretsGoToSQL+" ORDER BY id", state)
}

func (s *SQL) SecretRollout(ctx context.Context, ownerID, name string, limit int) (SecretRollout, error) {
	var out SecretRollout
	rows, err := s.query(ctx, `SELECT u.sandbox_id, u.version, u.written_at, u.error, COALESCE(c.version, 0), c.updated_at
		FROM sandboxes b JOIN secret_uses u ON u.sandbox_id = b.id
		LEFT JOIN secrets c ON c.owner_id = b.owner_id AND c.name = u.name
		WHERE b.owner_id = ? AND u.name = ? AND b.deleted_at IS NULL AND b.state NOT IN ('lost', 'error') ORDER BY u.sandbox_id`, ownerID, name)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var u SecretUse
		var sec Secret
		var written, updated any
		if err := rows.Scan(&id, &u.Version, &written, &u.Error, &sec.Version, &updated); err != nil {
			return out, err
		}
		if t := scanTimePtr(written); t != nil {
			u.WrittenAt = *t
		}
		if t := scanTimePtr(updated); t != nil {
			sec.UpdatedAt = *t
		}
		out.add(id, u, sec, limit)
	}
	return out, rows.Err()
}

func (s *SQL) ReconcileSecretUses(ctx context.Context) error {
	if _, err := s.exec(ctx, "DELETE FROM secret_uses WHERE NOT EXISTS (SELECT 1 FROM sandboxes b WHERE b.id = secret_uses.sandbox_id AND b.deleted_at IS NULL)"); err != nil {
		return err
	}
	_, err := s.exec(ctx, "UPDATE sandboxes SET secret_state = 2 WHERE "+s.byID(`secret_state = 1 AND deleted_at IS NULL AND EXISTS (
		SELECT 1 FROM secret_uses u LEFT JOIN secrets c ON c.owner_id = sandboxes.owner_id AND c.name = u.name
		WHERE u.sandbox_id = sandboxes.id AND (u.version <> COALESCE(c.version, 0) OR c.version IS NOT NULL AND (u.written_at IS NULL OR u.written_at <> c.updated_at)))`))
	return err
}

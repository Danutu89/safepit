package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

// Accounts for coding agents. One is kept as a secret whose name is
// "<agent>/<name>", which no named secret can have: versions, and the way of a
// new value into the sandboxes, are the same. ListSecrets leaves them out.

// AgentAccount is a secret that is an account.
type AgentAccount struct {
	Secret
	// Default: it is the one to use when only the agent is said.
	Default bool
}

// AgentAccountName is the name of the secret that is an account.
func AgentAccountName(agent, name string) string { return agent + "/" + name }

// CutAgentAccount undoes AgentAccountName; ok is false for a named secret.
func CutAgentAccount(secret string) (agent, name string, ok bool) { return strings.Cut(secret, "/") }

// AgentAccountStore is a part of Store.
type AgentAccountStore interface {
	// ListAgentAccounts returns the accounts of an owner by agent and name.
	ListAgentAccounts(ctx context.Context, ownerID string) ([]AgentAccount, error)
	// WriteAgentAccount is WriteSecret for an account. The first of an agent
	// becomes its default, and so does one with makeDefault.
	WriteAgentAccount(ctx context.Context, sec Secret, want *int64, makeDefault bool) (AgentAccount, error)
	// DeleteAgentAccount deletes the secret with that name. An agent whose
	// default is deleted has none.
	DeleteAgentAccount(ctx context.Context, ownerID, secret string) error
}

func isAccount(name string) bool { return strings.Contains(name, "/") }

// ---- memory ----

// defaultKey is a key of memData.AgentDefaults.
func defaultKey(ownerID, agent string) string { return agent + "/" + ownerID }

func (m *Memory) accounts(ownerID string) []AgentAccount {
	out := []AgentAccount{}
	for _, sec := range m.data.Secrets {
		if agent, name, ok := CutAgentAccount(sec.Name); ok && sec.OwnerID == ownerID {
			sec.Version = max(sec.Version, 1)
			out = append(out, AgentAccount{sec, m.data.AgentDefaults[defaultKey(ownerID, agent)] == name})
		}
	}
	sortAccounts(out)
	return out
}

func sortAccounts(l []AgentAccount) {
	slices.SortFunc(l, func(a, b AgentAccount) int { return strings.Compare(a.Name, b.Name) })
}

func (m *Memory) ListAgentAccounts(ctx context.Context, ownerID string) ([]AgentAccount, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.accounts(ownerID), nil
}

func (m *Memory) WriteAgentAccount(ctx context.Context, sec Secret, want *int64, makeDefault bool) (AgentAccount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	agent, name, ok := CutAgentAccount(sec.Name)
	if !ok {
		return AgentAccount{}, errors.New("not an account")
	}
	first := !slices.ContainsFunc(m.accounts(sec.OwnerID), func(a AgentAccount) bool { return strings.HasPrefix(a.Name, agent+"/") })
	sec, err := m.writeSecret(sec, want)
	if err != nil {
		return AgentAccount{}, err
	}
	key := defaultKey(sec.OwnerID, agent)
	if first || makeDefault {
		if m.data.AgentDefaults == nil {
			m.data.AgentDefaults = map[string]string{}
		}
		m.data.AgentDefaults[key] = name
	}
	return AgentAccount{sec, m.data.AgentDefaults[key] == name}, m.persist()
}

func (m *Memory) DeleteAgentAccount(ctx context.Context, ownerID, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	agent, name, ok := CutAgentAccount(secret)
	if !ok || !m.deleteSecret(ownerID, secret) {
		return ErrNotFound
	}
	if key := defaultKey(ownerID, agent); m.data.AgentDefaults[key] == name {
		delete(m.data.AgentDefaults, key)
	}
	return m.persist()
}

// ---- SQL ----

// agentDefaultsSchema is migration 29.
const agentDefaultsSchema = `
CREATE TABLE IF NOT EXISTS agent_defaults (
    owner_id TEXT NOT NULL,
    agent    TEXT NOT NULL,
    name     TEXT NOT NULL,
    PRIMARY KEY (owner_id, agent)
)
`

// defaultLock lets one change of the accounts that an owner has for an agent
// through at a time. It is taken before secretLock.
func defaultLock(ownerID, agent string) string { return "agent-accounts/" + ownerID + "/" + agent }

func (s *SQL) ListAgentAccounts(ctx context.Context, ownerID string) ([]AgentAccount, error) {
	list, err := s.listSecrets(ctx, " WHERE owner_id = ? AND name LIKE '%/%'", ownerID)
	if err != nil || len(list) == 0 {
		return []AgentAccount{}, err
	}
	defaults := map[string]bool{}
	rows, err := s.query(ctx, "SELECT agent, name FROM agent_defaults WHERE owner_id = ?", ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var agent, name string
		if err := rows.Scan(&agent, &name); err != nil {
			return nil, err
		}
		defaults[AgentAccountName(agent, name)] = true
	}
	out := make([]AgentAccount, len(list))
	for i, sec := range list {
		out[i] = AgentAccount{sec, defaults[sec.Name]}
	}
	sortAccounts(out)
	return out, rows.Err()
}

func (s *SQL) WriteAgentAccount(ctx context.Context, sec Secret, want *int64, makeDefault bool) (AgentAccount, error) {
	var out AgentAccount
	agent, name, ok := CutAgentAccount(sec.Name)
	if !ok {
		return out, errors.New("not an account")
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, defaultLock(sec.OwnerID, agent)); err != nil {
			return err
		}
		var others int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM secrets WHERE owner_id = ? AND substr(name, 1, ?) = ?"),
			sec.OwnerID, len(agent)+1, agent+"/").Scan(&others); err != nil {
			return err
		}
		var err error
		if out.Secret, err = s.writeSecret(ctx, tx, sec, want); err != nil {
			return err
		}
		if others == 0 || makeDefault {
			_, err := tx.ExecContext(ctx, s.rebind("INSERT INTO agent_defaults (owner_id, agent, name) VALUES (?, ?, ?) ON CONFLICT (owner_id, agent) DO UPDATE SET name = excluded.name"),
				sec.OwnerID, agent, name)
			out.Default = true
			return err
		}
		var def string
		err = tx.QueryRowContext(ctx, s.rebind("SELECT name FROM agent_defaults WHERE owner_id = ? AND agent = ?"), sec.OwnerID, agent).Scan(&def)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		out.Default = def == name
		return err
	})
	if err != nil {
		return AgentAccount{}, err
	}
	return out, nil
}

func (s *SQL) DeleteAgentAccount(ctx context.Context, ownerID, secret string) error {
	agent, name, ok := CutAgentAccount(secret)
	if !ok {
		return ErrNotFound
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, defaultLock(ownerID, agent)); err != nil {
			return err
		}
		if err := s.deleteSecret(ctx, tx, ownerID, secret); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.rebind("DELETE FROM agent_defaults WHERE owner_id = ? AND agent = ? AND name = ?"), ownerID, agent, name)
		return err
	})
}

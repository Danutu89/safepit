package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"time"
)

// IdempotentCall is a request that came with an Idempotency-Key, and its answer
// once there is one.
type IdempotentCall struct {
	// ID stands for the key and who sent it.
	ID string `json:"id"`
	// Fingerprint tells the request from another one under the same key.
	Fingerprint string `json:"fingerprint"`
	// Token is of the one process that works on it.
	Token string `json:"token"`
	// Status is the HTTP status of the answer, 0 while the request runs.
	Status int    `json:"status,omitempty"`
	Body   string `json:"body,omitempty"`
	// LockedUntil is when a request still running counts as given up.
	LockedUntil time.Time `json:"locked_until"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// IdempotencyStore remembers the answers of requests with an Idempotency-Key.
type IdempotencyStore interface {
	// BeginCall adds c and reports true, also over one that expired or, if it
	// was the same request, was given up. Otherwise it returns the one there.
	// c itself may be begun again: the answer to the first time may be lost.
	BeginCall(ctx context.Context, c IdempotentCall, now time.Time) (IdempotentCall, bool, error)
	// RenewCall puts off the LockedUntil of a running call.
	RenewCall(ctx context.Context, id, token string, until time.Time) error
	// FinishCall keeps the answer. ErrNotFound: somebody else took the call.
	FinishCall(ctx context.Context, id, token string, status int, body string, expires time.Time) error
	// DropCall forgets a running call, so that the key can be used again.
	DropCall(ctx context.Context, id, token string) error
	PruneCalls(ctx context.Context, now time.Time) (int64, error)
}

// free reports whether c may take the place of old.
func (c IdempotentCall) free(old IdempotentCall, now time.Time) bool {
	return !old.ExpiresAt.After(now) || old.Status == 0 && !old.LockedUntil.After(now) && old.Fingerprint == c.Fingerprint
}

// begun reports whether old is c, which runs.
func (c IdempotentCall) begun(old IdempotentCall) bool {
	return old.Token == c.Token && old.Status == 0
}

func (m *Memory) BeginCall(ctx context.Context, c IdempotentCall, now time.Time) (IdempotentCall, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.data.Calls[c.ID]; ok && !c.free(old, now) && !c.begun(old) {
		return old, false, nil
	}
	if m.data.Calls == nil {
		m.data.Calls = map[string]IdempotentCall{}
	}
	c.Status, c.Body = 0, ""
	m.data.Calls[c.ID] = c
	return c, true, m.persist()
}

// running changes a call that token works on.
func (m *Memory) running(id, token string, change func(*IdempotentCall) (keep bool)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.data.Calls[id]
	if !ok || c.Token != token || c.Status != 0 {
		return ErrNotFound
	}
	if change(&c) {
		m.data.Calls[id] = c
	} else {
		delete(m.data.Calls, id)
	}
	return m.persist()
}

func (m *Memory) RenewCall(ctx context.Context, id, token string, until time.Time) error {
	return m.running(id, token, func(c *IdempotentCall) bool { c.LockedUntil = until; return true })
}

func (m *Memory) FinishCall(ctx context.Context, id, token string, status int, body string, expires time.Time) error {
	return m.running(id, token, func(c *IdempotentCall) bool {
		c.Status, c.Body, c.ExpiresAt = status, body, expires
		return true
	})
}

func (m *Memory) DropCall(ctx context.Context, id, token string) error {
	return m.running(id, token, func(*IdempotentCall) bool { return false })
}

func (m *Memory) PruneCalls(ctx context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.data.Calls)
	maps.DeleteFunc(m.data.Calls, func(_ string, c IdempotentCall) bool { return !c.ExpiresAt.After(now) })
	if n -= len(m.data.Calls); n == 0 {
		return 0, nil
	}
	return int64(n), m.persist()
}

// callsSchema is migration 18.
func callsSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `
CREATE TABLE IF NOT EXISTS idempotent_calls (
    id            TEXT PRIMARY KEY,
    fingerprint   TEXT NOT NULL,
    token         TEXT NOT NULL,
    status        INTEGER NOT NULL DEFAULT 0,
    body          TEXT NOT NULL DEFAULT '',
    locked_until  ` + at + ` NOT NULL,
    expires_at    ` + at + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS idempotent_calls_expiry ON idempotent_calls (expires_at);
`
}

func (s *SQL) BeginCall(ctx context.Context, c IdempotentCall, now time.Time) (IdempotentCall, bool, error) {
	c.Status, c.Body = 0, ""
	for {
		err := affected(s.exec(ctx, `INSERT INTO idempotent_calls (id, fingerprint, token, locked_until, expires_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET fingerprint = excluded.fingerprint, token = excluded.token, status = 0, body = '',
				locked_until = excluded.locked_until, expires_at = excluded.expires_at
			WHERE idempotent_calls.expires_at <= ? OR idempotent_calls.status = 0 AND idempotent_calls.locked_until <= ? AND idempotent_calls.fingerprint = excluded.fingerprint`,
			c.ID, c.Fingerprint, c.Token, s.timeArg(c.LockedUntil), s.timeArg(c.ExpiresAt), s.timeArg(now), s.timeArg(now)))
		if !errors.Is(err, ErrNotFound) {
			return c, err == nil, err
		}
		var old IdempotentCall
		var locked, expires any
		err = s.queryRow(ctx, "SELECT id, fingerprint, token, status, body, locked_until, expires_at FROM idempotent_calls WHERE id = ?", c.ID).
			Scan(&old.ID, &old.Fingerprint, &old.Token, &old.Status, &old.Body, &locked, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			continue // dropped in between
		}
		old.LockedUntil, old.ExpiresAt = scanTime(locked), scanTime(expires)
		return old, err == nil && c.begun(old), err
	}
}

func (s *SQL) RenewCall(ctx context.Context, id, token string, until time.Time) error {
	return affected(s.exec(ctx, "UPDATE idempotent_calls SET locked_until = ? WHERE id = ? AND token = ? AND status = 0", s.timeArg(until), id, token))
}

func (s *SQL) FinishCall(ctx context.Context, id, token string, status int, body string, expires time.Time) error {
	return affected(s.exec(ctx, "UPDATE idempotent_calls SET status = ?, body = ?, expires_at = ? WHERE id = ? AND token = ? AND status = 0",
		status, body, s.timeArg(expires), id, token))
}

func (s *SQL) DropCall(ctx context.Context, id, token string) error {
	return affected(s.exec(ctx, "DELETE FROM idempotent_calls WHERE id = ? AND token = ? AND status = 0", id, token))
}

func (s *SQL) PruneCalls(ctx context.Context, now time.Time) (int64, error) {
	return s.pruned(ctx, "DELETE FROM idempotent_calls WHERE expires_at <= ?", s.timeArg(now))
}

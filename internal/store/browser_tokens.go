package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// The tokens that browsers open a terminal or a file with
// (docs/design/BROWSER-TOKEN.md). A row is good for one use, and after it for what
// was opened: while that is open, somebody looks whether the row is still there.

// BrowserToken is one of them, without the token itself.
type BrowserToken struct {
	Hash      string // HashKey of the token
	OwnerID   string
	Person    string // whose it is, as the service with the admin token calls them
	SandboxID string
	Action    string // proto.BrowserTerminal and the others
	Path      string // of the file
	AdminID   string // the admin token that it was made with
	// ExpiresAt is until when it can be used, and once it is, until when what it
	// opened may stay open.
	ExpiresAt time.Time
}

// BrowserTokenStore has those tokens.
type BrowserTokenStore interface {
	AddBrowserToken(ctx context.Context, t BrowserToken) error
	// UseBrowserToken takes a token that is good now, for the only time. What it
	// opens may stay open until then. ErrNotFound if there is none, or it was used,
	// has expired or was deleted.
	UseBrowserToken(ctx context.Context, hash string, now, until time.Time) (BrowserToken, error)
	// LiveBrowserTokens returns those of the hashes that are still there and have
	// not expired.
	LiveBrowserTokens(ctx context.Context, hashes []string, now time.Time) ([]string, error)
	// DeleteBrowserToken deletes one, if it is there: what it opened is closed.
	DeleteBrowserToken(ctx context.Context, hash string) error
	// DeleteBrowserTokensOf deletes all that a person has for one owner, used or not.
	DeleteBrowserTokensOf(ctx context.Context, owner, person string) error
	// PruneBrowserTokens deletes those that have expired.
	PruneBrowserTokens(ctx context.Context, now time.Time) error
}

// memBrowserToken is not kept in the file of the store: a restart closes what was
// open, and what was not used yet is asked for again.
type memBrowserToken struct {
	BrowserToken
	used bool
}

func (m *Memory) AddBrowserToken(ctx context.Context, t BrowserToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.browserTokens[t.Hash]; ok {
		return ErrConflict
	}
	m.browserTokens[t.Hash] = memBrowserToken{BrowserToken: t}
	return nil
}

func (m *Memory) UseBrowserToken(ctx context.Context, hash string, now, until time.Time) (BrowserToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.browserTokens[hash]
	if !ok || t.used || !t.ExpiresAt.After(now) {
		return BrowserToken{}, ErrNotFound
	}
	t.used, t.ExpiresAt = true, until.UTC()
	m.browserTokens[hash] = t
	return t.BrowserToken, nil
}

func (m *Memory) LiveBrowserTokens(ctx context.Context, hashes []string, now time.Time) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []string{}
	for _, h := range hashes {
		if t, ok := m.browserTokens[h]; ok && t.ExpiresAt.After(now) {
			out = append(out, h)
		}
	}
	return out, nil
}

func (m *Memory) DeleteBrowserToken(ctx context.Context, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.browserTokens, hash)
	return nil
}

func (m *Memory) DeleteBrowserTokensOf(ctx context.Context, owner, person string) error {
	return m.dropBrowserTokens(func(t memBrowserToken) bool { return t.OwnerID == owner && t.Person == person })
}

func (m *Memory) PruneBrowserTokens(ctx context.Context, now time.Time) error {
	return m.dropBrowserTokens(func(t memBrowserToken) bool { return !t.ExpiresAt.After(now) })
}

func (m *Memory) dropBrowserTokens(which func(memBrowserToken) bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, t := range m.browserTokens {
		if which(t) {
			delete(m.browserTokens, h)
		}
	}
	return nil
}

func (s *SQL) AddBrowserToken(ctx context.Context, t BrowserToken) error {
	return affected(s.exec(ctx, `INSERT INTO browser_tokens (hash, owner_id, person, sandbox_id, action, path, admin_id, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (hash) DO NOTHING`,
		t.Hash, t.OwnerID, t.Person, t.SandboxID, t.Action, t.Path, t.AdminID, s.timeArg(t.ExpiresAt)))
}

func (s *SQL) UseBrowserToken(ctx context.Context, hash string, now, until time.Time) (BrowserToken, error) {
	// One statement decides: of two gateways that got the same token, one changes
	// the row.
	res, err := s.exec(ctx, "UPDATE browser_tokens SET used_at = ?, expires_at = ? WHERE hash = ? AND used_at IS NULL AND expires_at > ?",
		s.timeArg(now), s.timeArg(until), hash, s.timeArg(now))
	if err != nil {
		return BrowserToken{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return BrowserToken{}, err
	} else if n == 0 {
		return BrowserToken{}, ErrNotFound
	}
	t := BrowserToken{Hash: hash}
	var expires any
	err = s.queryRow(ctx, "SELECT owner_id, person, sandbox_id, action, path, admin_id, expires_at FROM browser_tokens WHERE hash = ?", hash).
		Scan(&t.OwnerID, &t.Person, &t.SandboxID, &t.Action, &t.Path, &t.AdminID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return BrowserToken{}, ErrNotFound // deleted since: the person is out
	}
	t.ExpiresAt = scanTime(expires)
	return t, err
}

func (s *SQL) LiveBrowserTokens(ctx context.Context, hashes []string, now time.Time) ([]string, error) {
	out := []string{}
	for part := range slices.Chunk(hashes, 500) {
		args := []any{s.timeArg(now)}
		for _, h := range part {
			args = append(args, h)
		}
		live, err := s.strings(ctx, "SELECT hash FROM browser_tokens WHERE expires_at > ? AND hash IN ("+marks(len(part))+")", args...)
		if err != nil {
			return nil, err
		}
		out = append(out, live...)
	}
	return out, nil
}

func (s *SQL) DeleteBrowserToken(ctx context.Context, hash string) error {
	_, err := s.exec(ctx, "DELETE FROM browser_tokens WHERE hash = ?", hash)
	return err
}

func (s *SQL) DeleteBrowserTokensOf(ctx context.Context, owner, person string) error {
	_, err := s.exec(ctx, "DELETE FROM browser_tokens WHERE owner_id = ? AND person = ?", owner, person)
	return err
}

func (s *SQL) PruneBrowserTokens(ctx context.Context, now time.Time) error {
	_, err := s.exec(ctx, "DELETE FROM browser_tokens WHERE expires_at <= ?", s.timeArg(now))
	return err
}

// browserTokensSchema is migration 48.
func browserTokensSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `CREATE TABLE IF NOT EXISTS browser_tokens (
	hash       TEXT PRIMARY KEY,
	owner_id   TEXT NOT NULL,
	person     TEXT NOT NULL,
	sandbox_id TEXT NOT NULL,
	action     TEXT NOT NULL,
	path       TEXT NOT NULL,
	admin_id   TEXT NOT NULL,
	used_at    ` + at + `,
	expires_at ` + at + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS browser_tokens_person ON browser_tokens (owner_id, person);
CREATE INDEX IF NOT EXISTS browser_tokens_expiry ON browser_tokens (expires_at)`
}

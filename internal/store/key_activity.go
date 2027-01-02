package store

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
)

// KeyActivity is one thing that an API key was used for: a login of sp, a
// connection of an MCP client, or a call of an MCP tool.
type KeyActivity struct {
	ID string
	// KeyID is the key. For a token for one sandbox it is the key that the token
	// was made with, if there is one, and TokenID the token.
	KeyID, TokenID string
	Type           string // proto.ActivityLogin and the others
	Tool           string
	SandboxID      string
	OK             bool
	Client         string // JSON, as APIKey.LastClient
	At             time.Time
}

// KeyActivityStore has what keys were used for lately.
type KeyActivityStore interface {
	AddKeyActivity(ctx context.Context, as []KeyActivity) error
	// ListKeyActivity returns the newest of a key, the newest first: those after
	// since, and at most limit. With a token, only what came with that.
	ListKeyActivity(ctx context.Context, keyID, tokenID string, since time.Time, limit int) ([]KeyActivity, error)
	// PruneKeyActivity deletes what is from before the given time.
	PruneKeyActivity(ctx context.Context, before time.Time) error
}

// memoryActivity is how many of them Memory keeps, of all keys. They are not in
// its file: nobody needs them after a restart.
const memoryActivity = 5_000

func (m *Memory) AddKeyActivity(ctx context.Context, as []KeyActivity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keyActivity = append(m.keyActivity, as...)
	if over := len(m.keyActivity) - memoryActivity; over > 0 {
		m.keyActivity = slices.Delete(m.keyActivity, 0, over)
	}
	return nil
}

func (m *Memory) ListKeyActivity(ctx context.Context, keyID, tokenID string, since time.Time, limit int) ([]KeyActivity, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []KeyActivity{}
	for _, a := range m.keyActivity {
		if a.KeyID == keyID && (tokenID == "" || a.TokenID == tokenID) && a.At.After(since) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b KeyActivity) int { return cmp.Or(b.At.Compare(a.At), cmp.Compare(b.ID, a.ID)) })
	return out[:min(len(out), limit)], nil
}

func (m *Memory) PruneKeyActivity(ctx context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keyActivity = slices.DeleteFunc(m.keyActivity, func(a KeyActivity) bool { return a.At.Before(before) })
	return nil
}

const keyActivityCols = "id, key_id, token_id, type, tool, sandbox_id, ok, client, at"

func (s *SQL) AddKeyActivity(ctx context.Context, as []KeyActivity) error {
	for part := range slices.Chunk(as, 100) {
		var args []any
		for _, a := range part {
			args = append(args, a.ID, a.KeyID, a.TokenID, a.Type, a.Tool, a.SandboxID, s.boolArg(a.OK), a.Client, s.timeArg(a.At))
		}
		row := "(" + marks(9) + ")"
		// Again after an answer that got lost: they are there.
		if _, err := s.exec(ctx, "INSERT INTO key_activity ("+keyActivityCols+") VALUES "+row+strings.Repeat(", "+row, len(part)-1)+" ON CONFLICT (id) DO NOTHING", args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQL) ListKeyActivity(ctx context.Context, keyID, tokenID string, since time.Time, limit int) ([]KeyActivity, error) {
	q, args := "SELECT "+keyActivityCols+" FROM key_activity WHERE key_id = ? AND at > ?", []any{keyID, s.timeArg(since)}
	if tokenID != "" {
		q, args = q+" AND token_id = ?", append(args, tokenID)
	}
	rows, err := s.query(ctx, q+" ORDER BY at DESC, id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []KeyActivity{}
	for rows.Next() {
		var a KeyActivity
		var ok, at any
		if err := rows.Scan(&a.ID, &a.KeyID, &a.TokenID, &a.Type, &a.Tool, &a.SandboxID, &ok, &a.Client, &at); err != nil {
			return nil, err
		}
		a.OK, a.At = scanBool(ok), scanTime(at)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *SQL) PruneKeyActivity(ctx context.Context, before time.Time) error {
	_, err := s.exec(ctx, "DELETE FROM key_activity WHERE at < ?", s.timeArg(before))
	return err
}

// keyActivitySchema is migration 50.
func keyActivitySchema(pg bool) string {
	at, yesNo := "INTEGER", "INTEGER"
	if pg {
		at, yesNo = "TIMESTAMPTZ", "BOOLEAN"
	}
	return `CREATE TABLE IF NOT EXISTS key_activity (
	id         TEXT PRIMARY KEY,
	key_id     TEXT NOT NULL,
	token_id   TEXT NOT NULL,
	type       TEXT NOT NULL,
	tool       TEXT NOT NULL,
	sandbox_id TEXT NOT NULL,
	ok         ` + yesNo + ` NOT NULL,
	client     TEXT NOT NULL,
	at         ` + at + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS key_activity_key ON key_activity (key_id, at, id);
CREATE INDEX IF NOT EXISTS key_activity_at ON key_activity (at)`
}

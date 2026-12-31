package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const selectJoinTokenCols = "id, token_hash, created_at, expires_at, max_uses, uses, revoked_at, owner_id"

func scanJoinToken(sc interface{ Scan(...any) error }) (JoinToken, error) {
	var t JoinToken
	var created, expires, revoked any
	if err := sc.Scan(&t.ID, &t.TokenHash, &created, &expires, &t.MaxUses, &t.Uses, &revoked, &t.OwnerID); err != nil {
		return JoinToken{}, err
	}
	t.CreatedAt = scanTime(created)
	t.ExpiresAt = scanTimePtr(expires)
	t.RevokedAt = scanTimePtr(revoked)
	return t, nil
}

func (s *SQL) CreateJoinToken(ctx context.Context, t JoinToken) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	_, err := s.exec(ctx, `INSERT INTO join_tokens
		(id, token_hash, created_at, expires_at, max_uses, uses, revoked_at, owner_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.TokenHash, s.timeArg(t.CreatedAt), s.timePtr(t.ExpiresAt), t.MaxUses, t.Uses, s.timePtr(t.RevokedAt), t.OwnerID)
	if isUniqueErr(err) {
		return ErrConflict
	}
	return err
}

func (s *SQL) GetJoinToken(ctx context.Context, id string) (JoinToken, error) {
	t, err := scanJoinToken(s.queryRow(ctx, "SELECT "+selectJoinTokenCols+" FROM join_tokens WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return JoinToken{}, ErrNotFound
	}
	return t, err
}

func (s *SQL) GetJoinTokenByHash(ctx context.Context, hash string) (JoinToken, error) {
	t, err := scanJoinToken(s.queryRow(ctx, "SELECT "+selectJoinTokenCols+" FROM join_tokens WHERE token_hash = ?", hash))
	if errors.Is(err, sql.ErrNoRows) {
		return JoinToken{}, ErrNotFound
	}
	return t, err
}

func (s *SQL) ListJoinTokens(ctx context.Context) ([]JoinToken, error) {
	rows, err := s.query(ctx, "SELECT "+selectJoinTokenCols+" FROM join_tokens ORDER BY created_at, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JoinToken{}
	for rows.Next() {
		t, err := scanJoinToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *SQL) RevokeJoinToken(ctx context.Context, id string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	res, err := s.exec(ctx, "UPDATE join_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", s.timeArg(at), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQL) ConsumeJoinToken(ctx context.Context, hash string, now time.Time) (JoinToken, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var out JoinToken
	err := s.withTx(ctx, func(tx *sql.Tx) (err error) {
		out, err = s.consumeJoinToken(ctx, tx, hash, now)
		return err
	})
	if err != nil {
		return JoinToken{}, err
	}
	return out, nil
}

func (s *SQL) consumeJoinToken(ctx context.Context, tx *sql.Tx, hash string, now time.Time) (JoinToken, error) {
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE join_tokens SET uses = uses + 1
			WHERE token_hash = ? AND revoked_at IS NULL
			  AND (expires_at IS NULL OR expires_at > ?)
			  AND (max_uses = 0 OR uses < max_uses)`), hash, s.timeArg(now))
	if err != nil {
		return JoinToken{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return JoinToken{}, err
	}
	if n == 0 {
		return JoinToken{}, ErrJoinTokenInvalid
	}
	return scanJoinToken(tx.QueryRowContext(ctx, s.rebind("SELECT "+selectJoinTokenCols+" FROM join_tokens WHERE token_hash = ?"), hash))
}

var _ JoinTokenStore = (*SQL)(nil)

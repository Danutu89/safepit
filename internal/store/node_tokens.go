package store

import (
	"context"
	"database/sql"
	"time"
)

// NodeTokenStore has the atomic node token admin operations used by
// `sp node rotate` and `sp node revoke`. The SQL stores perform them in one
// statement/transaction so a concurrent heartbeat cannot resurrect a token.
type NodeTokenStore interface {
	// RevokeNodeToken clears the node's current and pending tokens, marks the
	// node revoked (stale heartbeat) and deletes its tunnel route rows.
	RevokeNodeToken(ctx context.Context, id string, now time.Time) error
	// RequestNodeTokenRotation flags the node to rotate at its next heartbeat.
	RequestNodeTokenRotation(ctx context.Context, id string) error
	// ClearNodeTokenRotation clears the rotation flag after a token was issued.
	ClearNodeTokenRotation(ctx context.Context, id string) error
}

func (s *SQL) RevokeNodeToken(ctx context.Context, id string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stale := time.Unix(1, 0).UTC()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.rebind(`UPDATE nodes SET
			token_hash = '', token_enc = NULL,
			pending_token_hash = '', pending_token_enc = NULL, pending_token_issued_at = NULL,
			token_rotate = ?, state = 'revoked', last_heartbeat = ?
			WHERE id = ?`), s.boolArg(false), s.timeArg(stale), id)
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
		_, err = tx.ExecContext(ctx, s.rebind("DELETE FROM node_routes WHERE node_id = ?"), id)
		return err
	})
}

// NodeHeartbeatStore upserts a heartbeat while refusing to overwrite a node
// that was revoked, or got other tokens, concurrently.
type NodeHeartbeatStore interface {
	// UpsertNodeIfNotRevoked inserts or updates n unless the stored row is
	// revoked or its token hashes, current and pending, are no longer those of
	// read, the row n was made from; reports whether the row was written. It
	// also keeps an operator-requested rotation flag set concurrently (OR).
	UpsertNodeIfNotRevoked(ctx context.Context, n, read Node) (bool, error)
}

func (s *SQL) UpsertNodeIfNotRevoked(ctx context.Context, n, read Node) (bool, error) {
	return s.upsertNode(ctx, s.db, n, &read)
}

// ClearNodeTokenRotation clears the forced rotation flag.
func (s *SQL) ClearNodeTokenRotation(ctx context.Context, id string) error {
	_, err := s.exec(ctx, "UPDATE nodes SET token_rotate = ? WHERE id = ?", s.boolArg(false), id)
	return err
}

func (s *SQL) RequestNodeTokenRotation(ctx context.Context, id string) error {
	res, err := s.exec(ctx, "UPDATE nodes SET token_rotate = ? WHERE id = ?", s.boolArg(true), id)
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

var _ NodeTokenStore = (*SQL)(nil)

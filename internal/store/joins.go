package store

import (
	"context"
	"errors"
	"time"
)

// ErrJoinTokenInvalid is returned by ConsumeJoinToken when the token hash
// matches no usable join token (unknown, revoked, expired or out of uses).
var ErrJoinTokenInvalid = errors.New("store: join token invalid")

// JoinToken is a join token row. Only the SHA-256 hash is stored; the
// plaintext is shown once by `sp token create` or the server at startup.
type JoinToken struct {
	ID        string     `json:"id"`
	TokenHash string     `json:"token_hash"`         // see HashJoinToken
	OwnerID   string     `json:"owner_id,omitempty"` // whose nodes join with it, see Node.OwnerID
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"` // nil = never expires
	MaxUses   int        `json:"max_uses"`             // 0 = unlimited
	Uses      int        `json:"uses"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// JoinTokenStore manages join tokens and consumes their uses atomically
// (including between two processes sharing a SQL store).
type JoinTokenStore interface {
	CreateJoinToken(ctx context.Context, t JoinToken) error
	GetJoinToken(ctx context.Context, id string) (JoinToken, error)
	GetJoinTokenByHash(ctx context.Context, hash string) (JoinToken, error)
	ListJoinTokens(ctx context.Context) ([]JoinToken, error)
	// RevokeJoinToken marks id revoked at the given time; ErrNotFound if the
	// id does not exist.
	RevokeJoinToken(ctx context.Context, id string, at time.Time) error
	// ConsumeJoinToken atomically checks that hash names a join token that is
	// not revoked, not expired at now, and still has uses left, increments its
	// uses and returns the updated row. Otherwise it returns ErrJoinTokenInvalid.
	ConsumeJoinToken(ctx context.Context, hash string, now time.Time) (JoinToken, error)
	// JoinOwnNode consumes the token with that hash, as ConsumeJoinToken does, and
	// records n as a node of the token's owner: both or neither. It returns a
	// *LimitError when that owner has as many as it may, and ErrConflict when
	// there is such a node of somebody else.
	JoinOwnNode(ctx context.Context, hash string, now time.Time, n Node) error
}

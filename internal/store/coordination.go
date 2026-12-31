package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrQuotaExceeded is the sentinel matched by QuotaError (errors.Is).
var ErrQuotaExceeded = errors.New("store: sandbox quota exceeded")

// Quota is how many live sandboxes there may be, the new one included; 0 or
// less is no limit.
type Quota struct {
	Owner int // of the sandbox's owner
	Key   int // created with the sandbox's API key
	// Now is when they start, for the limits of starts; zero is now.
	Now time.Time
	// OnOwn: they go to a node of their owner. Only for one that has no node yet,
	// see EnqueueSandbox.
	OnOwn bool
}

// Live counts the live sandboxes that a Quota is about.
type Live struct {
	Owned int // of the owner
	Keyed int // of those, made with the key
	// Own are those of Owned on nodes of the owner. It is only counted for
	// OwnerLimits.MaxOwnSandboxes.
	Own int
}

func (q Quota) now() time.Time {
	if q.Now.IsZero() {
		return time.Now()
	}
	return q.Now
}

// Check returns the *QuotaError of the first limit reached by the live
// sandboxes counted for the owner and for the key.
func (q Quota) Check(owned, keyed int) error { return q.CheckN(owned, keyed, 1) }

// CheckN is Check for n new sandboxes, of which all have to fit.
func (q Quota) CheckN(owned, keyed, n int) error {
	return q.check(OwnerLimits{}, Live{Owned: owned, Keyed: keyed}, n)
}

// check is CheckN with the limits of the owner, which win over q.Owner. Those on
// the owner's own nodes have a limit apart if it was set.
func (q Quota) check(l OwnerLimits, have Live, n int) error {
	most, ok := l.sandboxes(q.Owner)
	used, own := have.Owned, false
	if l.MaxOwnSandboxes != nil {
		if used, own = have.Owned-have.Own, q.OnOwn; own {
			most, ok = Limited(l.MaxOwnSandboxes)
			used = have.Own
		}
	}
	if ok && used+n > most {
		return &QuotaError{Max: most, Used: used, Own: own}
	}
	if q.Key > 0 && have.Keyed+n > q.Key {
		return &QuotaError{Max: q.Key, Used: have.Keyed, Key: true}
	}
	return nil
}

// checkNew returns why the owner o, nil when nothing was decided about them, may
// not have sbs too. Their storage is checked apart: it takes a query.
func (q Quota) checkNew(o *Owner, have Live, sbs []Sandbox) error {
	if err := cmp.Or(o.checkSuspended(), o.checkStarts()); err != nil {
		return err
	}
	var l OwnerLimits
	if o != nil {
		l = o.Limits
	}
	for _, sb := range sbs {
		if err := l.CheckSize(sb.VCPUs, sb.MemoryMiB, sb.DiskMiB); err != nil {
			return err
		}
	}
	return q.check(l, have, len(sbs))
}

// QuotaError is returned by CreateSandboxWithQuota when the owner, or the API
// key, already has the maximum number of live sandboxes.
type QuotaError struct {
	Max, Used int
	Key       bool // the limit is the API key's
	Own       bool // it is OwnerLimits.MaxOwnSandboxes
}

func (e *QuotaError) Error() string {
	if e.Key {
		return fmt.Sprintf("sandbox quota exceeded for this API key (max %d)", e.Max)
	}
	if e.Own {
		return fmt.Sprintf("sandbox quota exceeded for the own nodes of this owner (max %d)", e.Max)
	}
	return fmt.Sprintf("sandbox quota exceeded for owner (max %d)", e.Max)
}

// Is makes errors.Is(err, ErrQuotaExceeded) true.
func (e *QuotaError) Is(target error) bool { return target == ErrQuotaExceeded }

// Replica is a gateway process registered in the shared store for HA.
type Replica struct {
	ID           string    `json:"id"`
	InternalAddr string    `json:"internal_addr"` // relay Unix socket path
	StartedAt    time.Time `json:"started_at"`
	HeartbeatAt  time.Time `json:"heartbeat_at"`
	// Draining: it ends once what it has is over. It gets nothing new that
	// another replica can take.
	Draining bool `json:"draining,omitempty"`
	// Version, Host and Instance say which process of the installation it is,
	// for sp server status --all: only ListReplicas has them. One from before
	// they were kept has none.
	Version  string `json:"version,omitempty"`
	Host     string `json:"host,omitempty"`
	Instance string `json:"instance,omitempty"`

	Busy bool `json:"-"` // only of ListNodeRoutes: all tunnels of the node are in use there
}

// ReplicaStore keeps the gateway replicas sharing the store (optional; the
// SQL stores implement it, the memory store has a single-process version).
type ReplicaStore interface {
	// RegisterReplica upserts r and prunes replicas whose heartbeat is older
	// than staleBefore (along with their node routes).
	RegisterReplica(ctx context.Context, r Replica, staleBefore time.Time) error
	// HeartbeatReplica updates heartbeat_at; ErrNotFound when the row is gone.
	HeartbeatReplica(ctx context.Context, id string, at time.Time) error
	// DrainReplica marks the replica as draining; ErrNotFound when the row is
	// gone.
	DrainReplica(ctx context.Context, id string) error
	// DeleteReplica removes the replica row and its node routes.
	DeleteReplica(ctx context.Context, id string) error
	// ListReplicas returns replicas with heartbeat_at >= liveAfter.
	ListReplicas(ctx context.Context, liveAfter time.Time) ([]Replica, error)
}

// LeaseStore holds named leader leases (atomic acquire/renew/release).
type LeaseStore interface {
	// AcquireLease takes or keeps name for holder until now+ttl. It succeeds
	// when the lease is free, expired, or already held by holder.
	AcquireLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error)
	// RenewLease extends a lease still held by holder and not yet expired.
	RenewLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error)
	// ReleaseLease frees the lease if holder still holds it.
	ReleaseLease(ctx context.Context, name, holder string) error
}

// SandboxQuotaStore checks the quotas and inserts the sandbox in one
// write transaction (HA-safe across gateway processes).
type SandboxQuotaStore interface {
	// CreateSandboxWithQuota inserts sb unless that would exceed q; returns
	// *QuotaError when it would. The limits of the owner (OwnerStore) hold as
	// well, with a *LimitError, and a suspended owner gets a *SuspendedError.
	// The starts are counted with it. One whose owner may start nothing gets a
	// *StartsBlockedError. Lost sandboxes don't count, paused and
	// hibernated ones do.
	CreateSandboxWithQuota(ctx context.Context, sb Sandbox, q Quota) error
	// CreateSandboxesWithQuota inserts all of them, which have the same owner
	// and the same key, or none.
	CreateSandboxesWithQuota(ctx context.Context, sbs []Sandbox, q Quota) error
}

// RateLimitStore is a shared fixed-window rate limiter per key.
type RateLimitStore interface {
	// AllowRate counts one request for key in the window (windowSec seconds
	// long) containing now and reports whether count <= limit, plus
	// Retry-After, the seconds left in the window, when refused.
	AllowRate(ctx context.Context, key string, now time.Time, windowSec int64, limit int) (allowed bool, retryAfter int, err error)
	// PruneRates deletes the windows that are over. It reads all of them, so it
	// is not for every request.
	PruneRates(ctx context.Context, now time.Time, windowSec int64) error
}

// NodeRouteStore records which gateway replica holds tunnel connections for
// a node, so other replicas can relay requests to it.
type NodeRouteStore interface {
	// ReplaceNodeRoutes sets the replica's complete route map (node id ->
	// parked tunnel connections, 0 = all are in use) and drops rows that are no
	// longer present.
	ReplaceNodeRoutes(ctx context.Context, replicaID string, routes map[string]int, now time.Time) error
	// DeleteNodeRoutes removes every route of replicaID.
	DeleteNodeRoutes(ctx context.Context, replicaID string) error
	// ListNodeRoutes returns live replicas (other than excludeReplicaID) that
	// hold fresh routes for nodeID: those that drain last, those with parked
	// tunnels before the others, then by replica id. Versions before Busy skip
	// the others.
	ListNodeRoutes(ctx context.Context, nodeID, excludeReplicaID string, liveAfter, routeAfter time.Time) ([]Replica, error)
}

// SharedStore marks stores several processes can share (SQLite, Postgres).
// The memory/file store is single-process and does not implement it.
type SharedStore interface {
	Shared() bool
}

// SettingsStore holds a few shared HA settings (e.g. the encrypted join
// token) that every replica must read the same way.
type SettingsStore interface {
	// GetSetting returns the value saved for key, or ErrNotFound.
	GetSetting(ctx context.Context, key string) (string, error)
	// SetSettingIfAbsent inserts key only when it does not exist yet and
	// reports whether this call created it.
	SetSettingIfAbsent(ctx context.Context, key, value string) (bool, error)
	// SetSetting inserts or overwrites key.
	SetSetting(ctx context.Context, key, value string) error
	// SwapSetting replaces value only if it is still oldValue and reports
	// whether the swap happened (compare-and-swap for HA leaderless rotation).
	SwapSetting(ctx context.Context, key, oldValue, newValue string) (bool, error)
}

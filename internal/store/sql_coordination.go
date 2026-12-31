package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ---- replicas ----

// replicaNamesSchema is migration 40: which process each replica is.
func replicaNamesSchema(pg bool) string {
	add := "ALTER TABLE replicas ADD COLUMN "
	if pg {
		add += "IF NOT EXISTS "
	}
	return add + "version TEXT NOT NULL DEFAULT ''; " +
		add + "host TEXT NOT NULL DEFAULT ''; " +
		add + "instance TEXT NOT NULL DEFAULT ''"
}

func (s *SQL) RegisterReplica(ctx context.Context, r Replica, staleBefore time.Time) error {
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now().UTC()
	}
	if r.HeartbeatAt.IsZero() {
		r.HeartbeatAt = r.StartedAt
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM replicas WHERE heartbeat_at < ?"), s.timeArg(staleBefore)); err != nil {
			return err
		}
		for _, of := range []string{"node_routes", "owner_requests"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+of+" WHERE replica_id NOT IN (SELECT id FROM replicas)"); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO replicas (id, internal_addr, started_at, heartbeat_at, draining, version, host, instance)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				internal_addr = excluded.internal_addr, started_at = excluded.started_at,
				heartbeat_at = excluded.heartbeat_at, draining = excluded.draining,
				version = excluded.version, host = excluded.host, instance = excluded.instance`),
			r.ID, r.InternalAddr, s.timeArg(r.StartedAt), s.timeArg(r.HeartbeatAt), s.boolArg(r.Draining), r.Version, r.Host, r.Instance)
		return err
	})
}

func (s *SQL) HeartbeatReplica(ctx context.Context, id string, at time.Time) error {
	return s.updateReplica(ctx, "UPDATE replicas SET heartbeat_at = ? WHERE id = ?", s.timeArg(at), id)
}

func (s *SQL) DrainReplica(ctx context.Context, id string) error {
	return s.updateReplica(ctx, "UPDATE replicas SET draining = ? WHERE id = ?", s.boolArg(true), id)
}

func (s *SQL) updateReplica(ctx context.Context, query string, args ...any) error {
	res, err := s.exec(ctx, query, args...)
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

func (s *SQL) DeleteReplica(ctx context.Context, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		for _, of := range []string{"node_routes", "owner_requests"} {
			if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM "+of+" WHERE replica_id = ?"), id); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, s.rebind("DELETE FROM replicas WHERE id = ?"), id)
		return err
	})
}

func (s *SQL) ListReplicas(ctx context.Context, liveAfter time.Time) ([]Replica, error) {
	rows, err := s.query(ctx,
		"SELECT id, internal_addr, started_at, heartbeat_at, draining, version, host, instance FROM replicas WHERE heartbeat_at >= ? ORDER BY id",
		s.timeArg(liveAfter))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Replica{}
	for rows.Next() {
		var r Replica
		var started, hb, draining any
		if err := rows.Scan(&r.ID, &r.InternalAddr, &started, &hb, &draining, &r.Version, &r.Host, &r.Instance); err != nil {
			return nil, err
		}
		r.Draining = scanBool(draining)
		r.StartedAt = scanTime(started)
		r.HeartbeatAt = scanTime(hb)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- leases ----

func (s *SQL) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	now = now.UTC()
	expires := now.Add(ttl)
	res, err := s.exec(ctx, `INSERT INTO leases (name, holder, expires_at) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at
		WHERE leases.expires_at <= ? OR leases.holder = ?`,
		name, holder, s.timeArg(expires), s.timeArg(now), holder)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *SQL) RenewLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	now = now.UTC()
	res, err := s.exec(ctx,
		"UPDATE leases SET expires_at = ? WHERE name = ? AND holder = ? AND expires_at > ?",
		s.timeArg(now.Add(ttl)), name, holder, s.timeArg(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *SQL) ReleaseLease(ctx context.Context, name, holder string) error {
	_, err := s.exec(ctx, "DELETE FROM leases WHERE name = ? AND holder = ?", name, holder)
	return err
}

// ---- quota ----

// CreateSandboxWithQuota counts the owner's live sandboxes and inserts sb in
// one write transaction that holds the owner's lock, so concurrent creates on
// several gateway replicas cannot exceed q. A key has one owner, so the same
// lock serves its own limit.
func (s *SQL) CreateSandboxWithQuota(ctx context.Context, sb Sandbox, q Quota) error {
	return s.CreateSandboxesWithQuota(ctx, []Sandbox{sb}, q)
}

// countQuery counts what an owner has, and says what was decided about them.
const countQuery = `SELECT c.owned, c.keyed, ` + ownerDecided + ` FROM
	(SELECT COUNT(*) AS owned, COALESCE(SUM(CASE WHEN api_key_id = ? THEN 1 ELSE 0 END), 0) AS keyed
		FROM sandboxes WHERE owner_id = ? AND deleted_at IS NULL AND state <> 'lost') c
	LEFT JOIN owners o ON o.id = ?`

func (s *SQL) CreateSandboxesWithQuota(ctx context.Context, sbs []Sandbox, q Quota) error {
	if len(sbs) == 0 {
		return nil
	}
	return s.ownerTx(ctx, sbs[0].OwnerID, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, ownerLock(sbs[0].OwnerID)); err != nil {
			return err
		}
		return s.addSandboxes(ctx, tx, sbs, q)
	})
}

// addSandboxes is CreateSandboxesWithQuota under the lock of the owner.
func (s *SQL) addSandboxes(ctx context.Context, tx *sql.Tx, sbs []Sandbox, q Quota) error {
	owner := sbs[0].OwnerID
	var have Live
	var row ownerRow
	if err := tx.QueryRowContext(ctx, s.rebind(countQuery), sbs[0].APIKeyID, owner, owner).Scan(append([]any{&have.Owned, &have.Keyed}, row.dest()...)...); err != nil {
		return err
	}
	o, err := row.owner(owner)
	if err != nil {
		return err
	}
	if o != nil && o.Limits.MaxOwnSandboxes != nil {
		// All of them are on one side.
		if have.Own, q.OnOwn, err = s.onOwnNodes(ctx, tx, owner, sbs[0].NodeID); err != nil {
			return err
		}
	}
	if err := q.checkNew(o, have, sbs); err != nil {
		return err
	}
	if o != nil {
		if err := s.checkStorageTx(ctx, tx, owner, o.Limits, OwnerLimits.checkStorage); err != nil {
			return err
		}
	}
	if err := s.addStarts(ctx, tx, o, sbs, q.now()); err != nil {
		return err
	}
	due := guardText(o.Guard()) != ""
	for _, sb := range sbs {
		sb.GuardDue = due
		var one int
		err := tx.QueryRowContext(ctx, s.rebind("SELECT 1 FROM sandboxes WHERE id = ? LIMIT 1"), sb.ID).Scan(&one)
		if err == nil {
			return ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := s.insertSandboxRow(ctx, tx, sb); err != nil {
			return err
		}
	}
	return nil
}

// ---- rate limit ----

func (s *SQL) AllowRate(ctx context.Context, key string, now time.Time, windowSec int64, limit int) (bool, int, error) {
	window := now.Unix() - now.Unix()%windowSec
	var count int
	add := func(db interface {
		QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	}) error {
		return db.QueryRowContext(ctx, s.rebind(`INSERT INTO rate_windows (key, window_sec, count) VALUES (?, ?, 1)
			ON CONFLICT (key, window_sec) DO UPDATE SET count = rate_windows.count + 1
			RETURNING count`), key, window).Scan(&count)
	}
	var err error
	if s.pg {
		// A transaction of its own: one round trip, and whoever has the same key
		// waits for no other.
		err = add(s.db)
	} else {
		err = s.withTx(ctx, func(tx *sql.Tx) error { return add(tx) }) // for its retries
	}
	if err != nil {
		return false, 0, err
	}
	if count <= limit {
		return true, 0, nil
	}
	return false, int(window + windowSec - now.Unix()), nil
}

func (s *SQL) PruneRates(ctx context.Context, now time.Time, windowSec int64) error {
	// A minute of older ones stays, for clocks that differ. The current window
	// of a key can start earlier than that.
	_, err := s.exec(ctx, "DELETE FROM rate_windows WHERE window_sec < ?", now.Unix()-max(60, windowSec))
	return err
}

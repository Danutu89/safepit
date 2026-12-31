package store

import (
	"context"
	"database/sql"
	"time"
)

func (s *SQL) ReplaceNodeRoutes(ctx context.Context, replicaID string, routes map[string]int, now time.Time) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM node_routes WHERE replica_id = ?"), replicaID); err != nil {
			return err
		}
		for nodeID, conns := range routes {
			if conns < 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO node_routes (node_id, replica_id, conns, updated_at)
				VALUES (?, ?, ?, ?)`), nodeID, replicaID, conns, s.timeArg(now)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQL) DeleteNodeRoutes(ctx context.Context, replicaID string) error {
	_, err := s.exec(ctx, "DELETE FROM node_routes WHERE replica_id = ?", replicaID)
	return err
}

func (s *SQL) ListNodeRoutes(ctx context.Context, nodeID, excludeReplicaID string, liveAfter, routeAfter time.Time) ([]Replica, error) {
	rows, err := s.query(ctx, `SELECT rp.id, rp.internal_addr, rp.started_at, rp.heartbeat_at, CASE WHEN nr.conns > 0 THEN 0 ELSE 1 END AS busy, rp.draining
		FROM node_routes nr JOIN replicas rp ON rp.id = nr.replica_id
		WHERE nr.node_id = ? AND nr.replica_id <> ?
		  AND nr.updated_at >= ? AND rp.heartbeat_at >= ?
		ORDER BY rp.draining, busy, rp.id`,
		nodeID, excludeReplicaID, s.timeArg(routeAfter), s.timeArg(liveAfter))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Replica{}
	for rows.Next() {
		var r Replica
		var started, hb, draining any
		var busy int
		if err := rows.Scan(&r.ID, &r.InternalAddr, &started, &hb, &busy, &draining); err != nil {
			return nil, err
		}
		r.Draining = scanBool(draining)
		r.Busy = busy != 0
		r.StartedAt = scanTime(started)
		r.HeartbeatAt = scanTime(hb)
		out = append(out, r)
	}
	return out, rows.Err()
}

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The bucket of an owner for what the gateways carry to and from its own nodes
// (OwnerLimits.OwnNodesRate). It is one row, so all gateways take from the same
// one, and a restart doesn't fill it.

type trafficBucket struct {
	left float64
	at   time.Time
}

func (m *Memory) TrafficRates(ctx context.Context, owners []string) (map[string]proto.EgressRate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]proto.EgressRate{}
	for _, id := range owners {
		if r := m.data.Owners[id].Limits.OwnNodesRate; r != nil {
			out[id] = *r
		}
	}
	return out, nil
}

func (m *Memory) TakeTraffic(ctx context.Context, owner string, n int64, r proto.EgressRate, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	burst := float64(r.BurstBytes)
	b, ok := m.traffic[owner]
	if !ok {
		b = trafficBucket{left: burst, at: now}
	}
	if d := now.Sub(b.at); d > 0 {
		b.left, b.at = min(b.left+d.Seconds()*float64(r.BytesPerSec), burst), now
	}
	b.left = min(b.left-float64(n), burst)
	if m.traffic == nil {
		m.traffic = map[string]trafficBucket{}
	}
	m.traffic[owner] = b
	return int64(b.left), nil
}

// ratesAtOnce bounds the parameters of one query.
const ratesAtOnce = 500

func (s *SQL) TrafficRates(ctx context.Context, owners []string) (map[string]proto.EgressRate, error) {
	out := map[string]proto.EgressRate{}
	for part := range slices.Chunk(owners, ratesAtOnce) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		if err := s.trafficRates(ctx, out, args); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *SQL) trafficRates(ctx context.Context, out map[string]proto.EgressRate, ids []any) error {
	rows, err := s.query(ctx, "SELECT id, limits FROM owners WHERE id IN ("+marks(len(ids))+")", ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, limits string
		if err := rows.Scan(&id, &limits); err != nil {
			return err
		}
		var l OwnerLimits
		if err := json.Unmarshal([]byte(limits), &l); err != nil {
			return fmt.Errorf("store: the limits of the owner %s: %w", id, err)
		}
		if l.OwnNodesRate != nil {
			out[id] = *l.OwnNodesRate
		}
	}
	return rows.Err()
}

func (s *SQL) TakeTraffic(ctx context.Context, owner string, n int64, r proto.EgressRate, now time.Time) (int64, error) {
	least, most := "MIN", "MAX"
	if s.pg {
		least, most = "LEAST", "GREATEST"
	}
	const num = "CAST(? AS DOUBLE PRECISION)"
	// Clocks of gateways differ: the later one counts, so no time counts twice.
	q := `INSERT INTO owner_traffic (owner_id, bytes_left, at_us) VALUES (?, ` + least + `(` + num + `, ` + num + `), ?)
		ON CONFLICT (owner_id) DO UPDATE SET
			bytes_left = ` + least + `(` + num + `, ` + least + `(` + num + `, owner_traffic.bytes_left + ` + most + `(excluded.at_us - owner_traffic.at_us, 0) * ` + num + `) - ` + num + `),
			at_us = ` + most + `(owner_traffic.at_us, excluded.at_us)
		RETURNING bytes_left`
	burst := float64(r.BurstBytes)
	args := []any{owner, burst, burst - float64(n), now.UnixMicro(), burst, burst, float64(r.BytesPerSec) / 1e6, float64(n)}
	var left float64
	take := func(db interface {
		QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	}) error {
		return db.QueryRowContext(ctx, s.rebind(q), args...).Scan(&left)
	}
	var err error
	if s.pg {
		err = take(s.db) // one round trip
	} else {
		err = s.withTx(ctx, func(tx *sql.Tx) error { return take(tx) }) // for its retries
	}
	return int64(left), err
}

const trafficSchema = `
CREATE TABLE IF NOT EXISTS owner_traffic (
    owner_id   TEXT PRIMARY KEY,
    bytes_left DOUBLE PRECISION NOT NULL,
    at_us      BIGINT NOT NULL
)`

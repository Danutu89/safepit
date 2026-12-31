package store

import (
	"context"
	"time"
)

// Which sleep of a sandbox another node may take when its own is lost
// (docs/design/SEALED-SNAPSHOTS.md). A node keeps the record of a sleeping sandbox
// in the shared bucket, and says here which one counts. Before the guest runs again
// it has it cleared: what the row doesn't name, nobody takes by itself.

// SleepIs is what SetSleep found.
type SleepIs int

const (
	SleepSet     SleepIs = iota
	SleepBehind          // a later report was here before: nothing changed
	SleepMoving          // a move has the sandbox: nothing changed, ask again
	SleepForeign         // the sandbox is another node's
	SleepGone            // there is no such sandbox any more
)

// SleepStore says how the sandboxes sleep.
type SleepStore interface {
	// SetSleep writes down what node says of its sandbox: the record sleep counts,
	// or none if it is "". Of two reports the one with the higher n holds, whichever
	// comes first. at is the number that the row has now.
	SetSleep(ctx context.Context, node, id, sleep string, n int64) (is SleepIs, at int64, err error)
	// BeginTakeover is BeginMove for a sandbox whose node is lost, if nothing was
	// said of its sleep since the caller read sleep and n.
	BeginTakeover(ctx context.Context, id, moveID, from, to, sleep string, n int64) error
}

// sleepIs says why SetSleep changed nothing.
func sleepIs(sb Sandbox, node, sleep string, n int64) SleepIs {
	switch {
	case sb.NodeID != node:
		return SleepForeign
	case sb.MoveID != "":
		return SleepMoving
	case sb.SleepN == n && sb.Sleep == sleep:
		return SleepSet // said twice
	case sb.SleepN >= n:
		return SleepBehind
	}
	return SleepMoving // it changed in between
}

func (m *Memory) SetSleep(ctx context.Context, node, id, sleep string, n int64) (SleepIs, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.data.Sandboxes[id]
	if !ok || sb.DeletedAt != nil {
		return SleepGone, 0, nil
	}
	if sb.NodeID != node || sb.MoveID != "" || sb.SleepN >= n {
		return sleepIs(sb, node, sleep, n), sb.SleepN, nil
	}
	sb.Sleep, sb.SleepN = sleep, n
	m.data.Sandboxes[id] = sb
	return SleepSet, n, m.persist()
}

func (m *Memory) BeginTakeover(ctx context.Context, id, moveID, from, to, sleep string, n int64) error {
	return m.changeMove(id, func(s *Sandbox) bool {
		if s.MoveID != "" || s.NodeID != from || !movable(s.State) || s.Sleep != sleep || s.SleepN != n {
			return false
		}
		s.MoveID, s.MoveTo = moveID, to
		return true
	})
}

func (s *SQL) SetSleep(ctx context.Context, node, id, sleep string, n int64) (SleepIs, int64, error) {
	// One statement, as BeginTakeover is: one of the two is first. updated_at stays,
	// nothing that a client sees changed.
	res, err := s.exec(ctx, `UPDATE sandboxes SET sleep = ?, sleep_n = ?
		WHERE id = ? AND deleted_at IS NULL AND node_id = ? AND move_id = '' AND sleep_n < ?`, sleep, n, id, node, n)
	if err != nil {
		return 0, 0, err
	}
	if changed, err := res.RowsAffected(); err != nil {
		return 0, 0, err
	} else if changed > 0 {
		return SleepSet, n, nil
	}
	sb, err := s.GetSandbox(ctx, id)
	if err == ErrNotFound {
		return SleepGone, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	return sleepIs(sb, node, sleep, n), sb.SleepN, nil
}

func (s *SQL) BeginTakeover(ctx context.Context, id, moveID, from, to, sleep string, n int64) error {
	return affected(s.exec(ctx, `UPDATE sandboxes SET move_id = ?, move_to = ?, updated_at = ?
		WHERE id = ? AND deleted_at IS NULL AND move_id = '' AND node_id = ? AND state IN ('running', 'paused', 'hibernated')
			AND sleep = ? AND sleep_n = ?`,
		moveID, to, s.timeArg(time.Now().UTC()), id, from, sleep, n))
}

// sleepsSchema is migration 45.
func sleepsSchema(pg bool) string {
	add, no, flag := "ADD COLUMN ", "0", "INTEGER"
	if pg {
		add, no, flag = add+"IF NOT EXISTS ", "false", "BOOLEAN"
	}
	return "ALTER TABLE sandboxes " + add + "sleep TEXT NOT NULL DEFAULT ''; " +
		"ALTER TABLE sandboxes " + add + "sleep_n BIGINT NOT NULL DEFAULT 0; " +
		"ALTER TABLE sandbox_moves " + add + "lost " + flag + " NOT NULL DEFAULT " + no + "; " +
		"ALTER TABLE sandbox_moves " + add + "unreported " + flag + " NOT NULL DEFAULT " + no
}

package store

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"time"
)

// Moving a sandbox to another node (docs/design/MOVING.md). The row of the
// sandbox decides whose it is: FinishMove, one statement, is the moment when it
// is of the other node. A MoveRequest is what somebody asked for; the gateway
// that leads does it.

// States of a MoveRequest.
const (
	MoveWaiting = "waiting" // also between two tries
	MoveDone    = "done"
	MoveFailed  = "failed"
	MoveChecked = "checked" // Check: it could move
	MoveLost    = "lost"    // Lost: the sandbox ran, and is lost with its node
)

// MoveRequest asks for a sandbox to be moved. There is one for a sandbox: a new
// one takes the place of the last.
type MoveRequest struct {
	SandboxID string `json:"sandbox_id"`
	From      string `json:"from"`         // the node that it was on
	To        string `json:"to,omitempty"` // the node to move it to, "" = any. Once done, the one that it went to
	// Drain: From is being emptied, not only this one moved.
	Drain bool `json:"drain,omitempty"`
	Force bool `json:"force,omitempty"` // cut what is open
	Check bool `json:"check,omitempty"` // only say whether it could move
	// Lost: From is lost. The sandbox is taken from the shared bucket, or is lost
	// too. Unreported: also from a record that From could not tell about.
	Lost       bool `json:"lost,omitempty"`
	Unreported bool `json:"unreported,omitempty"`
	// Avoid is proto.NodeLabels as a string: it doesn't go to a node with these
	// either, as all of those are being emptied.
	Avoid string `json:"avoid,omitempty"`
	// Until is when a sandbox that is busy, or finds no room, is given up.
	Until     time.Time `json:"until"`
	State     string    `json:"state"`
	Note      string    `json:"note,omitempty"` // why it waits or failed
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MoveStore has the moves.
type MoveStore interface {
	// BeginMove marks a sandbox that is on the node from, and that no other move
	// has, as moving to the node to. ErrNotFound for any other.
	BeginMove(ctx context.Context, id, moveID, from, to string) error
	// FinishMove makes the sandbox one of the node that it was moving to.
	// ErrNotFound: the move is not the one under way.
	FinishMove(ctx context.Context, id, moveID string, evs ...Event) error
	// CancelMove takes the mark away. ErrNotFound as for FinishMove.
	CancelMove(ctx context.Context, id, moveID string) error
	// ListMoving returns the live sandboxes that have the mark.
	ListMoving(ctx context.Context) ([]Sandbox, error)

	RequestMoves(ctx context.Context, rs []MoveRequest) error
	// AnswerMove writes To, State and Note of r, unless another request took its
	// place: then ErrNotFound.
	AnswerMove(ctx context.Context, r MoveRequest) error
	// ListMoves returns the requests, the oldest first. from and sandboxID leave
	// out others, unless they are "".
	ListMoves(ctx context.Context, from, sandboxID string) ([]MoveRequest, error)
	// PruneMoves deletes the requests that ended before that.
	PruneMoves(ctx context.Context, before time.Time) error
}

func movable(state string) bool {
	return state == "running" || state == "paused" || state == "hibernated"
}

func (m *Memory) changeMove(id string, change func(s *Sandbox) bool, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil || !change(&s) {
		return ErrNotFound
	}
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	m.addEvents(evs...)
	return m.persist()
}

func (m *Memory) BeginMove(ctx context.Context, id, moveID, from, to string) error {
	return m.changeMove(id, func(s *Sandbox) bool {
		if s.MoveID != "" || s.NodeID != from || !movable(s.State) {
			return false
		}
		s.MoveID, s.MoveTo = moveID, to
		return true
	})
}

func (m *Memory) FinishMove(ctx context.Context, id, moveID string, evs ...Event) error {
	return m.changeMove(id, func(s *Sandbox) bool {
		if moveID == "" || s.MoveID != moveID {
			return false
		}
		s.NodeID, s.MoveID, s.MoveTo, s.Suspended, s.GuardDue = s.MoveTo, "", "", "", true
		s.Moves++
		return true
	}, evs...)
}

func (m *Memory) CancelMove(ctx context.Context, id, moveID string) error {
	return m.changeMove(id, func(s *Sandbox) bool {
		if moveID == "" || s.MoveID != moveID {
			return false
		}
		s.MoveID, s.MoveTo = "", ""
		return true
	})
}

func (m *Memory) ListMoving(ctx context.Context) ([]Sandbox, error) {
	all, err := m.ListSandboxes(ctx, "")
	return slices.DeleteFunc(all, func(s Sandbox) bool { return s.MoveID == "" }), err
}

func (m *Memory) RequestMoves(ctx context.Context, rs []MoveRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data.Moves == nil {
		m.data.Moves = map[string]MoveRequest{}
	}
	for _, r := range rs {
		m.data.Moves[r.SandboxID] = r
	}
	return m.persist()
}

func (m *Memory) AnswerMove(ctx context.Context, r MoveRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.data.Moves[r.SandboxID]
	if !ok || !old.CreatedAt.Equal(r.CreatedAt) {
		return ErrNotFound
	}
	old.To, old.State, old.Note, old.UpdatedAt = r.To, r.State, r.Note, time.Now().UTC()
	m.data.Moves[r.SandboxID] = old
	return m.persist()
}

func (m *Memory) ListMoves(ctx context.Context, from, sandboxID string) ([]MoveRequest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []MoveRequest{}
	for _, r := range m.data.Moves {
		if (from == "" || r.From == from) && (sandboxID == "" || r.SandboxID == sandboxID) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b MoveRequest) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.SandboxID, b.SandboxID))
	})
	return out, nil
}

func (m *Memory) PruneMoves(ctx context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.data.Moves)
	for id, r := range m.data.Moves {
		if r.State != MoveWaiting && r.UpdatedAt.Before(before) {
			delete(m.data.Moves, id)
		}
	}
	if len(m.data.Moves) == n {
		return nil
	}
	return m.persist()
}

func (s *SQL) BeginMove(ctx context.Context, id, moveID, from, to string) error {
	return affected(s.exec(ctx, `UPDATE sandboxes SET move_id = ?, move_to = ?, updated_at = ?
		WHERE id = ? AND deleted_at IS NULL AND move_id = '' AND node_id = ? AND state IN ('running', 'paused', 'hibernated')`,
		moveID, to, s.timeArg(time.Now().UTC()), id, from))
}

func (s *SQL) FinishMove(ctx context.Context, id, moveID string, evs ...Event) error {
	return s.changeSandbox(ctx, sandboxUpdate{
		id: id, set: "node_id = move_to, move_id = '', move_to = '', moves = moves + 1, suspended = '', guard_due = ?, updated_at = ?",
		setArgs: []any{s.boolArg(true), s.timeArg(time.Now().UTC())},
		and:     "move_id = ? AND move_id <> ''", andArgs: []any{moveID},
	}, evs)
}

func (s *SQL) CancelMove(ctx context.Context, id, moveID string) error {
	return affected(s.exec(ctx, "UPDATE sandboxes SET move_id = '', move_to = '', updated_at = ? WHERE id = ? AND deleted_at IS NULL AND move_id = ? AND move_id <> ''",
		s.timeArg(time.Now().UTC()), id, moveID))
}

func (s *SQL) ListMoving(ctx context.Context) ([]Sandbox, error) {
	return s.sandboxes(ctx, "SELECT "+selectSandboxCols+" FROM sandboxes WHERE deleted_at IS NULL AND move_id <> '' ORDER BY created_at, id")
}

func (s *SQL) RequestMoves(ctx context.Context, rs []MoveRequest) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		for _, r := range slices.SortedFunc(slices.Values(rs), func(a, b MoveRequest) int { return cmp.Compare(a.SandboxID, b.SandboxID) }) {
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO sandbox_moves (sandbox_id, from_node, to_node, drain, force, only_check, lost, unreported, avoid, until, state, note, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (sandbox_id) DO UPDATE SET from_node = excluded.from_node, to_node = excluded.to_node, drain = excluded.drain,
					force = excluded.force, only_check = excluded.only_check, lost = excluded.lost, unreported = excluded.unreported, avoid = excluded.avoid, until = excluded.until, state = excluded.state, note = excluded.note,
					created_at = excluded.created_at, updated_at = excluded.updated_at`),
				r.SandboxID, r.From, r.To, s.boolArg(r.Drain), s.boolArg(r.Force), s.boolArg(r.Check), s.boolArg(r.Lost), s.boolArg(r.Unreported), r.Avoid, s.timeArg(r.Until), r.State, r.Note,
				s.timeArg(r.CreatedAt), s.timeArg(r.UpdatedAt)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQL) AnswerMove(ctx context.Context, r MoveRequest) error {
	return affected(s.exec(ctx, "UPDATE sandbox_moves SET to_node = ?, state = ?, note = ?, updated_at = ? WHERE sandbox_id = ? AND created_at = ?",
		r.To, r.State, r.Note, s.timeArg(time.Now().UTC()), r.SandboxID, s.timeArg(r.CreatedAt)))
}

func (s *SQL) ListMoves(ctx context.Context, from, sandboxID string) ([]MoveRequest, error) {
	rows, err := s.query(ctx, `SELECT sandbox_id, from_node, to_node, drain, force, only_check, lost, unreported, avoid, until, state, note, created_at, updated_at FROM sandbox_moves
		WHERE (? = '' OR from_node = ?) AND (? = '' OR sandbox_id = ?) ORDER BY created_at, sandbox_id`, from, from, sandboxID, sandboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MoveRequest{}
	for rows.Next() {
		var r MoveRequest
		var drain, force, check, lost, unreported, until, created, updated any
		if err := rows.Scan(&r.SandboxID, &r.From, &r.To, &drain, &force, &check, &lost, &unreported, &r.Avoid, &until, &r.State, &r.Note, &created, &updated); err != nil {
			return nil, err
		}
		r.Drain, r.Force, r.Check = scanBool(drain), scanBool(force), scanBool(check)
		r.Lost, r.Unreported = scanBool(lost), scanBool(unreported)
		r.Until, r.CreatedAt, r.UpdatedAt = scanTime(until), scanTime(created), scanTime(updated)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *SQL) PruneMoves(ctx context.Context, before time.Time) error {
	_, err := s.exec(ctx, "DELETE FROM sandbox_moves WHERE state <> ? AND updated_at < ?", MoveWaiting, s.timeArg(before))
	return err
}

// movesSchema is migration 39.
func movesSchema(pg bool) string {
	add, at, no, flag := "ALTER TABLE sandboxes ADD COLUMN ", "INTEGER", "0", "INTEGER"
	if pg {
		add, at, no, flag = add+"IF NOT EXISTS ", "TIMESTAMPTZ", "false", "BOOLEAN"
	}
	return add + "move_id TEXT NOT NULL DEFAULT ''; " +
		add + "move_to TEXT NOT NULL DEFAULT ''; " +
		add + "moves INTEGER NOT NULL DEFAULT 0; " + `
CREATE TABLE IF NOT EXISTS sandbox_moves (
	sandbox_id TEXT PRIMARY KEY,
	from_node  TEXT NOT NULL,
	to_node    TEXT NOT NULL,
	drain      ` + flag + ` NOT NULL DEFAULT ` + no + `,
	force      ` + flag + ` NOT NULL DEFAULT ` + no + `,
	only_check ` + flag + ` NOT NULL DEFAULT ` + no + `,
	until      ` + at + ` NOT NULL,
	state      TEXT NOT NULL,
	note       TEXT NOT NULL DEFAULT '',
	created_at ` + at + ` NOT NULL,
	updated_at ` + at + ` NOT NULL
);`
}

// movingIndex is migration 41.
const movingIndex = "CREATE INDEX IF NOT EXISTS sandboxes_moving ON sandboxes (move_to) WHERE move_id <> '' AND deleted_at IS NULL"

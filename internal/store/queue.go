package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// Sandboxes that wait for a free place. One is not in the table of sandboxes,
// so whatever counts, reaps, suspends or lists those needs to know nothing of
// it, until it gets a place: then it is in both, as a sandbox that is being
// created and as what has to be done if that doesn't work out.
//
// A gateway works on one with a claim, a word of its own that runs out. The
// order holds because an owner has at most one that is claimed and has no place
// yet.

// StateQueued is the State of QueuedSandbox.Sandbox.
const StateQueued = "queued"

// QueuePlace is where a sandbox is in the queue of its owner.
type QueuePlace struct {
	Position  int   // 1 for the next one
	Seq       int64 // QueuedSandbox.Seq
	ExpiresAt time.Time
}

// MaxQueued is how many an owner can have waiting.
const MaxQueued = 100

// LimitQueued is the name of the *LimitError for one more than MaxQueued.
const LimitQueued = "max_queued"

// QueuedSandbox is a sandbox that waits for a free place.
type QueuedSandbox struct {
	// Sandbox is what is shown of it.
	Sandbox Sandbox `json:"sandbox"`
	// KeyMax is Quota.Key of its key, when it came.
	KeyMax int `json:"key_max,omitempty"`
	// Seq is its place among those of its owner.
	Seq       int64     `json:"seq"`
	ExpiresAt time.Time `json:"expires_at"`
	// Request is what who calls the store needs to make it. Only ClaimQueued
	// returns it.
	Request string `json:"request,omitempty"`
	// Attempts is how often it could not be started, and RetryAt when to try
	// again.
	Attempts   int        `json:"attempts,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
	Claim      string     `json:"claim,omitempty"`
	ClaimUntil *time.Time `json:"claim_until,omitempty"`
	// Placement is the side it can only start on, one of proto.Placement*, "" when
	// that is decided then.
	Placement string `json:"placement,omitempty"`
	// Placed: it has its place, as a sandbox in the state "creating".
	Placed bool `json:"placed,omitempty"`
}

// Claimed reports whether somebody works on it.
func (w QueuedSandbox) Claimed(now time.Time) bool {
	return w.Claim != "" && w.ClaimUntil != nil && w.ClaimUntil.After(now)
}

// QueueStore has the sandboxes that wait for a free place.
type QueueStore interface {
	// EnqueueSandbox adds w to the queue of its owner and reports whether it did:
	// not when there is a place within q and nobody waits for it. One whose key
	// has no place left waits for none that another one could have, and neither do
	// those for the nodes of the owner (OnOwn of q) and for others wait for each
	// other when they have a limit each. It returns a
	// *LimitError for more than MaxQueued or for a size over a limit, and a
	// *SuspendedError.
	EnqueueSandbox(ctx context.Context, w QueuedSandbox, q Quota, evs ...Event) (bool, error)
	// ListQueued returns those of an owner ("" = of all), by owner and in order.
	ListQueued(ctx context.Context, ownerID string) ([]QueuedSandbox, error)
	GetQueued(ctx context.Context, id string) (QueuedSandbox, error)
	// LiveSandboxes counts what Quota counts of an owner, by API key.
	LiveSandboxes(ctx context.Context, ownerID string) (map[string]int, error)
	// ClaimQueued takes one until then. ErrConflict: somebody else has it, or, as
	// long as it has no place, another one of its owner. A *SuspendedError: it
	// has no place, and gets none now.
	ClaimQueued(ctx context.Context, id, claim string, now, until time.Time) (QueuedSandbox, error)
	// RenewQueued returns ErrNotFound when the claim is gone.
	RenewQueued(ctx context.Context, id, claim string, until time.Time) error
	// PlaceQueued is CreateSandboxWithQuota for a claimed one, whose id sb has.
	// ErrNotFound: the claim is gone.
	PlaceQueued(ctx context.Context, claim string, sb Sandbox, q Quota) error
	// RequeueSandbox gives a claimed one back, without its place. failed counts
	// as one of its Attempts.
	RequeueSandbox(ctx context.Context, id, claim string, retryAt *time.Time, failed bool) error
	// StartedQueued is UpdateSandbox for one that was placed, which leaves the
	// queue. ErrNotFound: it was deleted. ErrConflict: somebody else has it now.
	StartedQueued(ctx context.Context, claim string, sb Sandbox, evs ...Event) error
	// EndQueued deletes one for good. Without a claim, ErrConflict is one that
	// has a place: it is a sandbox now, and DeleteSandbox deletes both.
	EndQueued(ctx context.Context, id, claim string, evs ...Event) error
}

// Fits reports whether one more sandbox is within q and the limits of its owner.
func (q Quota) Fits(l OwnerLimits, have Live) bool { return q.check(l, have, 1) == nil }

// waits reports whether one more sandbox with the key keyID has to wait, behind
// the others of its owner or for a place.
func (q Quota) waits(l OwnerLimits, keyID string, live map[string]int, own int, queue []QueuedSandbox) bool {
	have := Live{Keyed: live[keyID], Own: own}
	for _, n := range live {
		have.Owned += n
	}
	if q.check(l, have, 1) != nil {
		return true
	}
	other := proto.PlacementOwn
	if q.OnOwn {
		other = proto.PlacementShared
	}
	return slices.ContainsFunc(queue, func(w QueuedSandbox) bool {
		return !w.Placed && (w.KeyMax <= 0 || live[w.Sandbox.APIKeyID] < w.KeyMax) && (l.MaxOwnSandboxes == nil || w.Placement != other)
	})
}

// enqueue checks w against what its owner o has, and gives it its place. noStart
// is why it can't start now, of the limits of starts.
func (w *QueuedSandbox) enqueue(o *Owner, q Quota, live map[string]int, own int, queue []QueuedSandbox, noStart error) (bool, error) {
	if err := cmp.Or(o.checkSuspended(), o.checkStarts()); err != nil {
		return false, err
	}
	var l OwnerLimits
	if o != nil {
		l = o.Limits
	}
	if err := l.CheckSize(w.Sandbox.VCPUs, w.Sandbox.MemoryMiB, w.Sandbox.DiskMiB); err != nil {
		return false, err
	}
	if le := (*LimitError)(nil); errors.As(noStart, &le) && le.RetryAfter == 0 {
		return false, noStart // for that, waiting is in vain
	}
	if noStart == nil && !q.waits(l, w.Sandbox.APIKeyID, live, own, queue) {
		return false, nil
	}
	waiting := 0
	for _, old := range queue {
		w.Seq = max(w.Seq, old.Seq)
		if !old.Placed {
			waiting++
		}
	}
	if waiting >= MaxQueued {
		return false, &LimitError{Name: LimitQueued, Max: MaxQueued, Used: int64(waiting)}
	}
	w.Seq++
	w.KeyMax = q.Key
	return true, nil
}

// claimable returns why who asks can't have w, one of queue, at now.
func (w QueuedSandbox) claimable(o *Owner, queue []QueuedSandbox, now time.Time) error {
	if w.Claimed(now) {
		return ErrConflict
	}
	if w.Placed {
		return nil
	}
	if err := o.checkSuspended(); err != nil {
		return err
	}
	if slices.ContainsFunc(queue, func(x QueuedSandbox) bool { return !x.Placed && x.Claimed(now) }) {
		return ErrConflict
	}
	return nil
}

func sortQueue(l []QueuedSandbox) {
	slices.SortFunc(l, func(a, b QueuedSandbox) int {
		return cmp.Or(cmp.Compare(a.Sandbox.OwnerID, b.Sandbox.OwnerID), cmp.Compare(a.Seq, b.Seq))
	})
}

// ---- memory ----

func (m *Memory) queueOf(owner string) []QueuedSandbox {
	out := []QueuedSandbox{}
	for _, w := range m.data.Queue {
		if owner == "" || w.Sandbox.OwnerID == owner {
			w.Request = ""
			out = append(out, w)
		}
	}
	sortQueue(out)
	return out
}

func (m *Memory) live(owner string) map[string]int {
	n := map[string]int{}
	for _, sb := range m.data.Sandboxes {
		if sb.OwnerID == owner && sb.DeletedAt == nil && sb.State != "lost" {
			n[sb.APIKeyID]++
		}
	}
	return n
}

func (m *Memory) EnqueueSandbox(ctx context.Context, w QueuedSandbox, q Quota, evs ...Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := w.Sandbox.OwnerID
	o := m.owner(owner)
	if yes, err := w.enqueue(o, q, m.live(owner), m.ownSandboxes(owner), m.queueOf(owner), m.startsLeft(o, 1, q.now())); !yes {
		return false, err
	}
	if _, ok := m.data.Queue[w.Sandbox.ID]; ok {
		return false, ErrConflict
	}
	if m.data.Queue == nil {
		m.data.Queue = map[string]QueuedSandbox{}
	}
	m.data.Queue[w.Sandbox.ID] = w
	m.addEvents(evs...)
	return true, m.persist()
}

func (m *Memory) ListQueued(ctx context.Context, ownerID string) ([]QueuedSandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.queueOf(ownerID), nil
}

func (m *Memory) GetQueued(ctx context.Context, id string) (QueuedSandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	w, ok := m.data.Queue[id]
	if !ok {
		return QueuedSandbox{}, ErrNotFound
	}
	w.Request = ""
	return w, nil
}

func (m *Memory) LiveSandboxes(ctx context.Context, ownerID string) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.live(ownerID), nil
}

func (m *Memory) ClaimQueued(ctx context.Context, id, claim string, now, until time.Time) (QueuedSandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.data.Queue[id]
	if !ok {
		return QueuedSandbox{}, ErrNotFound
	}
	if err := w.claimable(m.owner(w.Sandbox.OwnerID), m.queueOf(w.Sandbox.OwnerID), now); err != nil {
		return QueuedSandbox{}, err
	}
	w.Claim, w.ClaimUntil = claim, &until
	m.data.Queue[id] = w
	return w, m.persist()
}

func (m *Memory) RenewQueued(ctx context.Context, id, claim string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.data.Queue[id]
	if !ok || w.Claim != claim {
		return ErrNotFound
	}
	w.ClaimUntil = &until
	m.data.Queue[id] = w
	return m.persist()
}

func (m *Memory) PlaceQueued(ctx context.Context, claim string, sb Sandbox, q Quota) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.data.Queue[sb.ID]
	if !ok || w.Claim != claim || w.Placed {
		return ErrNotFound
	}
	if err := m.addSandboxes([]Sandbox{sb}, q); err != nil {
		return err
	}
	w.Placed = true
	m.data.Queue[sb.ID] = w
	return m.persist()
}

// unplace forgets the sandbox that a queued one was becoming.
func (m *Memory) unplace(id string) {
	if sb, ok := m.data.Sandboxes[id]; ok && sb.DeletedAt == nil {
		delete(m.data.Sandboxes, id)
		m.noteDisk(id, time.Now())
		delete(m.data.SecretUses, id)
		m.forgetStarts(id)
	}
}

func (m *Memory) RequeueSandbox(ctx context.Context, id, claim string, retryAt *time.Time, failed bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.data.Queue[id]
	if !ok || w.Claim != claim {
		return ErrNotFound
	}
	if w.Placed {
		m.unplace(id)
	}
	w.Claim, w.ClaimUntil, w.Placed, w.RetryAt = "", nil, false, retryAt
	if failed {
		w.Attempts++
	}
	m.data.Queue[id] = w
	return m.persist()
}

func (m *Memory) StartedQueued(ctx context.Context, claim string, sb Sandbox, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, waits := m.data.Queue[sb.ID]
	old, ok := m.data.Sandboxes[sb.ID]
	ok = ok && old.DeletedAt == nil
	switch {
	case waits && w.Claim != claim, !waits && ok:
		return ErrConflict
	case !waits, !ok:
		return ErrNotFound
	}
	delete(m.data.Queue, sb.ID)
	return m.updateSandbox(sb, evs...)
}

func (m *Memory) EndQueued(ctx context.Context, id, claim string, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.data.Queue[id]
	if !ok || claim != "" && w.Claim != claim {
		return ErrNotFound
	}
	if w.Placed {
		if claim == "" {
			return ErrConflict
		}
		m.unplace(id)
	}
	delete(m.data.Queue, id)
	m.addEvents(evs...)
	return m.persist()
}

// ---- SQL ----

// queueSchema is migration 32.
func queueSchema(pg bool) string {
	at, flag := "INTEGER", "INTEGER NOT NULL DEFAULT 0"
	if pg {
		at, flag = "TIMESTAMPTZ", "BOOLEAN NOT NULL DEFAULT false"
	}
	return `
CREATE TABLE IF NOT EXISTS sandbox_queue (
    sandbox_id  TEXT PRIMARY KEY,
    owner_id    TEXT NOT NULL,
    seq         BIGINT NOT NULL,
    sandbox     TEXT NOT NULL,
    key_max     INTEGER NOT NULL DEFAULT 0,
    request     TEXT NOT NULL,
    expires_at  ` + at + ` NOT NULL,
    attempts    INTEGER NOT NULL DEFAULT 0,
    retry_at    ` + at + `,
    claim       TEXT NOT NULL DEFAULT '',
    claim_until ` + at + `,
    placed      ` + flag + `
);
CREATE INDEX IF NOT EXISTS sandbox_queue_owner ON sandbox_queue (owner_id, seq);
`
}

const (
	queueCols    = "sandbox_id, owner_id, seq, sandbox, key_max, expires_at, attempts, retry_at, claim, claim_until, placed, placement"
	insertQueued = "INSERT INTO sandbox_queue (" + queueCols + ", request) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	liveQuery    = "SELECT api_key_id, COUNT(*) FROM sandboxes WHERE owner_id = ? AND deleted_at IS NULL AND state <> 'lost' GROUP BY api_key_id"
)

func (s *SQL) queuedArgs(w QueuedSandbox) ([]any, error) {
	shown, err := json.Marshal(w.Sandbox)
	if err != nil {
		return nil, err
	}
	return []any{w.Sandbox.ID, w.Sandbox.OwnerID, w.Seq, string(shown), w.KeyMax, s.timeArg(w.ExpiresAt), w.Attempts, s.timePtr(w.RetryAt),
		w.Claim, s.timePtr(w.ClaimUntil), s.boolArg(w.Placed), w.Placement, w.Request}, nil
}

// querier is a transaction or the database.
type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

func (s *SQL) queue(ctx context.Context, db querier, where string, args ...any) ([]QueuedSandbox, error) {
	rows, err := db.QueryContext(ctx, s.rebind("SELECT "+queueCols+" FROM sandbox_queue"+where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QueuedSandbox{}
	for rows.Next() {
		var w QueuedSandbox
		var id, owner, shown string
		var expires, retry, until, placed any
		if err := rows.Scan(&id, &owner, &w.Seq, &shown, &w.KeyMax, &expires, &w.Attempts, &retry, &w.Claim, &until, &placed, &w.Placement); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(shown), &w.Sandbox); err != nil {
			return nil, fmt.Errorf("store: the queued sandbox %s: %w", id, err)
		}
		w.ExpiresAt, w.RetryAt, w.ClaimUntil, w.Placed = scanTime(expires), scanTimePtr(retry), scanTimePtr(until), scanBool(placed)
		out = append(out, w)
	}
	sortQueue(out)
	return out, rows.Err()
}

func (s *SQL) liveBy(ctx context.Context, db querier, owner string) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, s.rebind(liveQuery), owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return nil, err
		}
		out[key] = n
	}
	return out, rows.Err()
}

func (s *SQL) EnqueueSandbox(ctx context.Context, w QueuedSandbox, q Quota, evs ...Event) (queued bool, err error) {
	owner, first := w.Sandbox.OwnerID, w
	err = s.ownerTx(ctx, owner, func(tx *sql.Tx) error {
		w, queued = first, false
		if err := s.txLock(ctx, tx, ownerLock(owner)); err != nil {
			return err
		}
		o, err := s.decided(ctx, tx, owner)
		if err != nil {
			return err
		}
		live, err := s.liveBy(ctx, tx, owner)
		if err != nil {
			return err
		}
		own := 0
		if o != nil && o.Limits.MaxOwnSandboxes != nil {
			if own, _, err = s.onOwnNodes(ctx, tx, owner, ""); err != nil {
				return err
			}
		}
		queue, err := s.queue(ctx, tx, " WHERE owner_id = ?", owner)
		if err != nil {
			return err
		}
		noStart := s.startsLeft(ctx, tx, o, 1, q.now())
		if noStart != nil && !errors.As(noStart, new(*LimitError)) {
			return noStart
		}
		if queued, err = w.enqueue(o, q, live, own, queue, noStart); !queued {
			return err
		}
		args, err := s.queuedArgs(w)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.rebind(insertQueued), args...); isUniqueErr(err) {
			return ErrConflict
		} else if err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
	return queued && err == nil, err
}

func (s *SQL) ListQueued(ctx context.Context, ownerID string) ([]QueuedSandbox, error) {
	if ownerID == "" {
		return s.queue(ctx, s.rdb, "")
	}
	return s.queue(ctx, s.rdb, " WHERE owner_id = ?", ownerID)
}

func (s *SQL) GetQueued(ctx context.Context, id string) (QueuedSandbox, error) {
	return s.queuedOne(ctx, s.rdb, id)
}

func (s *SQL) queuedOne(ctx context.Context, db querier, id string) (QueuedSandbox, error) {
	l, err := s.queue(ctx, db, " WHERE sandbox_id = ?", id)
	if err != nil {
		return QueuedSandbox{}, err
	}
	if len(l) == 0 {
		return QueuedSandbox{}, ErrNotFound
	}
	return l[0], nil
}

func (s *SQL) LiveSandboxes(ctx context.Context, ownerID string) (map[string]int, error) {
	return s.liveBy(ctx, s.rdb, ownerID)
}

// withQueued runs do with the one named id, under the lock of its owner.
func (s *SQL) withQueued(ctx context.Context, id string, do func(*sql.Tx, QueuedSandbox) error) error {
	w, err := s.queuedOne(ctx, s.db, id) // for its owner, who stays the same
	if err != nil {
		return err
	}
	owner := w.Sandbox.OwnerID
	return s.ownerTx(ctx, owner, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, ownerLock(owner)); err != nil {
			return err
		}
		w, err := s.queuedOne(ctx, tx, id) // as it is with the lock
		if err != nil {
			return err
		}
		return do(tx, w)
	})
}

func (s *SQL) ClaimQueued(ctx context.Context, id, claim string, now, until time.Time) (out QueuedSandbox, err error) {
	err = s.withQueued(ctx, id, func(tx *sql.Tx, w QueuedSandbox) error {
		o, err := s.decided(ctx, tx, w.Sandbox.OwnerID)
		if err != nil {
			return err
		}
		queue, err := s.queue(ctx, tx, " WHERE owner_id = ?", w.Sandbox.OwnerID)
		if err != nil {
			return err
		}
		if err := w.claimable(o, queue, now); err != nil {
			return err
		}
		w.Claim, w.ClaimUntil = claim, &until
		out = w
		return tx.QueryRowContext(ctx, s.rebind("UPDATE sandbox_queue SET claim = ?, claim_until = ? WHERE sandbox_id = ? RETURNING request"),
			claim, s.timeArg(until), id).Scan(&out.Request)
	})
	if err != nil {
		return QueuedSandbox{}, err
	}
	return out, nil
}

func (s *SQL) RenewQueued(ctx context.Context, id, claim string, until time.Time) error {
	return affected(s.exec(ctx, "UPDATE sandbox_queue SET claim_until = ? WHERE sandbox_id = ? AND claim = ?", s.timeArg(until), id, claim))
}

func (s *SQL) PlaceQueued(ctx context.Context, claim string, sb Sandbox, q Quota) error {
	return s.withQueued(ctx, sb.ID, func(tx *sql.Tx, w QueuedSandbox) error {
		if w.Claim != claim || w.Placed {
			return ErrNotFound
		}
		if err := s.addSandboxes(ctx, tx, []Sandbox{sb}, q); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.rebind("UPDATE sandbox_queue SET placed = ? WHERE sandbox_id = ?"), s.boolArg(true), sb.ID)
		return err
	})
}

// unplace forgets the sandbox that a queued one was becoming.
func (s *SQL) unplace(ctx context.Context, tx *sql.Tx, id string) error {
	for _, q := range []string{forgetStart, "DELETE FROM secret_uses WHERE sandbox_id = ?", "DELETE FROM sandboxes WHERE id = ? AND deleted_at IS NULL"} {
		if _, err := tx.ExecContext(ctx, s.rebind(q), id); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQL) RequeueSandbox(ctx context.Context, id, claim string, retryAt *time.Time, failed bool) error {
	return s.withQueued(ctx, id, func(tx *sql.Tx, w QueuedSandbox) error {
		if w.Claim != claim {
			return ErrNotFound
		}
		if w.Placed {
			if err := s.unplace(ctx, tx, id); err != nil {
				return err
			}
		}
		if failed {
			w.Attempts++
		}
		_, err := tx.ExecContext(ctx, s.rebind("UPDATE sandbox_queue SET claim = '', claim_until = NULL, placed = ?, retry_at = ?, attempts = ? WHERE sandbox_id = ?"),
			s.boolArg(false), s.timePtr(retryAt), w.Attempts, id)
		return err
	})
}

func (s *SQL) StartedQueued(ctx context.Context, claim string, sb Sandbox, evs ...Event) error {
	return s.ownerTx(ctx, sb.OwnerID, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, ownerLock(sb.OwnerID)); err != nil {
			return err
		}
		w, err := s.queuedOne(ctx, tx, sb.ID)
		waits := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var one int
		err = tx.QueryRowContext(ctx, s.rebind("SELECT 1 FROM sandboxes WHERE id = ? AND deleted_at IS NULL"), sb.ID).Scan(&one)
		ok := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case waits && w.Claim != claim, !waits && ok:
			return ErrConflict
		case !waits, !ok:
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM sandbox_queue WHERE sandbox_id = ?"), sb.ID); err != nil {
			return err
		}
		u, err := s.updateSandbox(sb)
		if err != nil {
			return err
		}
		q, args := u.query()
		if err := affected(tx.ExecContext(ctx, s.rebind(q), args...)); err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
}

func (s *SQL) EndQueued(ctx context.Context, id, claim string, evs ...Event) error {
	return s.withQueued(ctx, id, func(tx *sql.Tx, w QueuedSandbox) error {
		if claim != "" && w.Claim != claim {
			return ErrNotFound
		}
		if w.Placed {
			if claim == "" {
				return ErrConflict
			}
			if err := s.unplace(ctx, tx, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM sandbox_queue WHERE sandbox_id = ?"), id); err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
}

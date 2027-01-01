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

// The limits for owners that whoever runs the server can't trust yet
// (docs/ADMIN-API.md, Guards), as far as the database checks them, and which
// nodes don't know yet what an owner may do.

// The names of these limits.
const (
	LimitSnapshots    = "max_snapshots"
	LimitRequests     = "max_requests"
	LimitStartsMinute = "max_starts_minute"
	LimitStartsHour   = "max_starts_hour"
	LimitStartsDay    = "max_starts_day"
	LimitIdlePauseMin = "idle_pause_min_sec"
	LimitIdlePauseMax = "idle_pause_max_sec"
)

// StartsBlockedError is returned for what would start a sandbox of an owner who
// may start none.
type StartsBlockedError struct{ Why proto.StartsBlocked }

func (e *StartsBlockedError) Error() string { return e.Why.Message }

func (o *Owner) checkStarts() error {
	if o != nil && o.StartsBlocked != nil {
		return &StartsBlockedError{Why: *o.StartsBlocked}
	}
	return nil
}

// Guard is what the nodes have to know of o, for any sandbox. nil is an owner
// about whom nothing was decided.
func (o *Owner) Guard() proto.NodeGuard {
	if o == nil {
		return proto.NodeGuard{}
	}
	g := proto.NodeGuard{NoStart: o.StartsBlocked, IdlePause: o.Limits.IdlePause, MaxRun: o.Limits.MaxRun, Egress: o.Limits.EgressRate}
	if o.Limits.CPU == proto.CPUShared {
		if g.CPU = o.CPU; g.CPU == nil {
			g.CPU = &proto.CPUGuard{}
		}
	}
	return g
}

// CPULimited is until when each sandbox of o has 1 vCPU, nil when it is over.
func (o *Owner) CPULimited(now time.Time) *proto.CPULimited {
	if o == nil || o.CPU == nil || o.CPU.Limited == nil || !now.Before(o.CPU.Limited.Until) {
		return nil
	}
	return o.CPU.Limited
}

// limitCPU has the sandboxes of o have 1 vCPU until then, because of what one of
// them had used at the time at. It reports whether that is news.
func (o *Owner) limitCPU(at, until time.Time) bool {
	if o.Limits.CPU != proto.CPUShared || !until.After(at) {
		return false
	}
	next := proto.CPUGuard{Limited: &proto.CPULimited{Since: at.UTC(), Until: until.UTC()}}
	if o.CPU != nil {
		if next.Lifted = o.CPU.Lifted; next.Lifted != nil && !at.After(*next.Lifted) {
			return false // it was used before that
		}
		if was := o.CPU.Limited; was != nil && at.Before(was.Until) {
			if !until.After(was.Until) {
				return false
			}
			next.Limited.Since = was.Since
		}
	}
	o.CPU = &next
	return true
}

func (o *Owner) liftCPU(at time.Time) bool {
	if o.Limits.CPU != proto.CPUShared {
		return false
	}
	at = at.UTC()
	o.CPU = &proto.CPUGuard{Lifted: &at}
	return true
}

// GuardOf is what its node has to know of s, whose owner is o.
func GuardOf(o *Owner, s Sandbox) proto.NodeGuard {
	g := o.Guard()
	g.IdlePauseSec = &s.IdlePauseSec
	return g
}

// ofOwner is the part of g that is not about one sandbox.
func ofOwner(g proto.NodeGuard) proto.NodeGuard {
	g.IdlePauseSec = nil
	return g
}

// CheckIdlePause refuses what a client asks for (IdleLimits.IdlePauseSec) and
// sandboxes of the owner can't have.
func (l OwnerLimits) CheckIdlePause(sec int) error {
	p := l.IdlePause
	if p == nil || sec == 0 {
		return nil
	}
	if sec < 0 {
		if p.CanDisable {
			return nil
		}
		return &LimitError{Name: LimitIdlePauseMax, Max: int64(p.MaxSec), Asked: int64(sec)}
	}
	if p.MaxSec > 0 && sec > p.MaxSec {
		return &LimitError{Name: LimitIdlePauseMax, Max: int64(p.MaxSec), Asked: int64(sec)}
	}
	if sec < p.MinSec {
		return &LimitError{Name: LimitIdlePauseMin, Max: int64(p.MinSec), Asked: int64(sec)}
	}
	return nil
}

// guardText is g to compare it with another one, "" when it says nothing.
func guardText(g proto.NodeGuard) string {
	b, _ := json.Marshal(g)
	if string(b) == "{}" {
		return ""
	}
	return string(b)
}

// snapshots is how many there may be when the server allows flag (0 = any).
func (l OwnerLimits) snapshots(flag int) (int, bool) {
	if l.MaxSnapshots != nil {
		return Limited(l.MaxSnapshots)
	}
	return flag, flag > 0
}

func (l OwnerLimits) checkSnapshots(owned, flag int) error {
	most, ok := l.snapshots(flag)
	if !ok || owned < most {
		return nil
	}
	return &LimitError{Name: LimitSnapshots, Max: int64(most), Used: int64(owned)}
}

// ---- starts ----

// Start is one that StartLimits counts.
type Start struct {
	OwnerID   string    `json:"owner_id"`
	SandboxID string    `json:"sandbox_id"`
	At        time.Time `json:"at"`
}

func today(now time.Time) time.Time { return now.UTC().Truncate(24 * time.Hour) }

// startsKept is from when on a start may still count at now. An hour more is for
// replicas whose clocks differ.
func startsKept(now time.Time) time.Time {
	return today(now).Add(-2 * time.Hour)
}

// checkStarts returns why n more can't start now. newest is the time of the
// newest start but skip, nil when there are not as many, and since how many
// there were after a time.
func checkStarts(l *proto.StartLimits, n int, now time.Time, newest func(skip int) (*time.Time, error), since func(time.Time) (int, error)) error {
	if l == nil {
		return nil
	}
	var over *LimitError
	for _, w := range []struct {
		name  string
		limit *int
		from  time.Time                    // what starts after it counts
		ends  func(at time.Time) time.Time // when a start at that time doesn't any more
	}{
		{LimitStartsMinute, l.Minute, now.Add(-time.Minute), func(at time.Time) time.Time { return at.Add(time.Minute) }},
		{LimitStartsHour, l.Hour, now.Add(-time.Hour), func(at time.Time) time.Time { return at.Add(time.Hour) }},
		{LimitStartsDay, l.Day, today(now).Add(-1), func(time.Time) time.Time { return today(now).AddDate(0, 0, 1) }},
	} {
		most, ok := Limited(w.limit)
		if !ok {
			continue
		}
		e := &LimitError{Name: w.name, Max: int64(most), Asked: int64(n)}
		if n <= most {
			// With this one gone there is room for n.
			at, err := newest(most - n)
			if err != nil {
				return err
			}
			if at == nil || !at.After(w.from) {
				continue
			}
			e.RetryAfter = max(w.ends(*at).Sub(now), time.Second)
		}
		used, err := since(w.from)
		if err != nil {
			return err
		}
		e.Used = int64(used)
		// The one to wait for is the one that takes longest, which is never for
		// more than a limit allows at all.
		if over == nil || over.RetryAfter != 0 && (e.RetryAfter == 0 || e.RetryAfter > over.RetryAfter) {
			over = e
		}
	}
	if over == nil {
		return nil
	}
	return over
}

// StartsLeft reports whether one more sandbox may start when there were as many
// as in u.
func (l OwnerLimits) StartsLeft(u proto.StartsInUse) bool {
	if l.MaxStarts == nil {
		return true
	}
	for _, w := range []struct {
		limit *int
		used  int
	}{{l.MaxStarts.Minute, u.Minute}, {l.MaxStarts.Hour, u.Hour}, {l.MaxStarts.Day, u.Day}} {
		if most, ok := Limited(w.limit); ok && w.used >= most {
			return false
		}
	}
	return true
}

func startsText(e *LimitError) string {
	in := map[string]string{LimitStartsMinute: "in a minute", LimitStartsHour: "in an hour", LimitStartsDay: "in a day (UTC)"}[e.Name]
	if e.RetryAfter == 0 {
		return fmt.Sprintf("%d sandboxes at once is more than the %d that this owner may start %s", e.Asked, e.Max, in)
	}
	return fmt.Sprintf("this owner may start %d sandboxes %s, and has started %d", e.Max, in, e.Used)
}

// GuardStore has what the limits of this file need besides the owner.
type GuardStore interface {
	// StartsOfOwner counts as StartLimits does.
	StartsOfOwner(ctx context.Context, ownerID string, now time.Time) (proto.StartsInUse, error)
	// ForgetStarts takes back the starts of sandboxes that never ran.
	ForgetStarts(ctx context.Context, sandboxIDs ...string) error

	// SetRequests notes that n requests of an owner are open at a replica. With a
	// limit of 0 or more it does so only if all of them, with those of the other
	// replicas that said something since liveAfter, are not more than that.
	SetRequests(ctx context.Context, ownerID, replicaID string, n, limit int, liveAfter time.Time) (ok bool, err error)

	// ListGuardDue returns the live sandboxes whose node doesn't know what their
	// owner may do now (Sandbox.GuardDue).
	ListGuardDue(ctx context.Context) ([]Sandbox, error)
	// MarkGuarded notes that the node of a live sandbox was told g, which is that
	// of GuardOf. ErrConflict: that isn't what holds any more, or the sandbox is on
	// another node. It is due again then, also if another look marked it: g may have
	// got to the node after what that one told. An empty g is one that nobody knows
	// the fate of.
	MarkGuarded(ctx context.Context, id, nodeID string, g proto.NodeGuard) error

	// LimitCPU has each sandbox of an owner have 1 vCPU until then, for what one
	// of them had used at the time at. The same again changes nothing, nor does it
	// without proto.CPUShared or when LiftCPU came after at.
	LimitCPU(ctx context.Context, ownerID string, at, until time.Time) error
	// LiftCPU ends that, and has the counting begin again.
	LiftCPU(ctx context.Context, ownerID string, at time.Time) (Owner, error)
}

// guardDue reports whether a node may have to be told of s.
func (s Sandbox) guardDue() bool {
	return s.GuardDue && s.DeletedAt == nil && s.State != "lost" && s.State != "error"
}

// ---- memory ----

// startsLeft returns why o can't start n more. The caller holds m.mu.
func (m *Memory) startsLeft(o *Owner, n int, now time.Time) error {
	if o == nil || o.Limits.MaxStarts == nil {
		return nil
	}
	mine := m.startsOf(o.ID)
	return checkStarts(o.Limits.MaxStarts, n, now, func(skip int) (*time.Time, error) {
		if skip >= len(mine) {
			return nil, nil
		}
		return &mine[skip], nil
	}, func(from time.Time) (int, error) { return after(mine, from), nil })
}

// addStarts notes that sbs start. The caller holds m.mu.
func (m *Memory) addStarts(o *Owner, sbs []Sandbox, now time.Time) {
	if o == nil || o.Limits.MaxStarts == nil {
		return
	}
	m.data.Starts = slices.DeleteFunc(m.data.Starts, func(st Start) bool { return st.OwnerID == o.ID && st.At.Before(startsKept(now)) })
	for _, sb := range sbs {
		m.data.Starts = append(m.data.Starts, Start{OwnerID: o.ID, SandboxID: sb.ID, At: now.UTC()})
	}
}

// startsOf are the times of the starts of an owner, the newest first.
func (m *Memory) startsOf(owner string) []time.Time {
	var out []time.Time
	for _, st := range m.data.Starts {
		if st.OwnerID == owner {
			out = append(out, st.At)
		}
	}
	slices.SortFunc(out, func(a, b time.Time) int { return b.Compare(a) })
	return out
}

func after(all []time.Time, from time.Time) (n int) {
	for _, at := range all {
		if at.After(from) {
			n++
		}
	}
	return n
}

func (m *Memory) StartsOfOwner(ctx context.Context, ownerID string, now time.Time) (proto.StartsInUse, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	all := m.startsOf(ownerID)
	return proto.StartsInUse{Minute: after(all, now.Add(-time.Minute)), Hour: after(all, now.Add(-time.Hour)), Day: after(all, today(now).Add(-1))}, nil
}

func (m *Memory) ForgetStarts(ctx context.Context, sandboxIDs ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.forgetStarts(sandboxIDs...) {
		return m.persist()
	}
	return nil
}

func (m *Memory) forgetStarts(ids ...string) bool {
	had := len(m.data.Starts)
	m.data.Starts = slices.DeleteFunc(m.data.Starts, func(st Start) bool { return slices.Contains(ids, st.SandboxID) })
	return len(m.data.Starts) != had
}

func (m *Memory) SetRequests(ctx context.Context, ownerID, replicaID string, n, limit int, liveAfter time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit >= 0 {
		all := n
		for id, open := range m.requests[ownerID] {
			if r, ok := m.replicas[id]; ok && id != replicaID && !r.HeartbeatAt.Before(liveAfter) {
				all += open
			}
		}
		if all > limit {
			return false, nil
		}
	}
	if m.requests == nil {
		m.requests = map[string]map[string]int{}
	}
	if m.requests[ownerID] == nil {
		m.requests[ownerID] = map[string]int{}
	}
	if m.requests[ownerID][replicaID] = n; n == 0 {
		delete(m.requests[ownerID], replicaID)
	}
	return true, nil
}

func (m *Memory) ListGuardDue(ctx context.Context) ([]Sandbox, error) {
	return m.sandboxes(Sandbox.guardDue), nil
}

func (m *Memory) MarkGuarded(ctx context.Context, id, nodeID string, g proto.NodeGuard) error {
	stale := false
	err := m.changeSandbox(id, func(s *Sandbox) error {
		stale = s.NodeID != nodeID || guardText(GuardOf(m.owner(s.OwnerID), *s)) != guardText(g)
		s.GuardDue = stale
		return nil
	})
	if err == nil && stale {
		return ErrConflict
	}
	return err
}

func (m *Memory) LimitCPU(ctx context.Context, ownerID string, at, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.owner(ownerID)
	if o == nil || !o.limitCPU(at, until) {
		return nil
	}
	_, err := m.changeOwner(ownerID, time.Now().UTC(), func(now *Owner) error {
		now.CPU = o.CPU
		return nil
	})
	return err
}

func (m *Memory) LiftCPU(ctx context.Context, ownerID string, at time.Time) (Owner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.anyOwner(ownerID)
	if o == nil {
		return Owner{}, ErrNotFound
	}
	if !o.liftCPU(at) {
		return *o, nil
	}
	return m.changeOwner(ownerID, at.UTC(), func(now *Owner) error {
		now.CPU = o.CPU
		return nil
	})
}

// ---- SQL ----

// guardsSchema is migration 34.
func guardsSchema(pg bool) string {
	at, add, yes := "INTEGER", "ADD COLUMN", "INTEGER NOT NULL DEFAULT 0"
	due := "guard_due = 1"
	if pg {
		at, add, yes, due = "TIMESTAMPTZ", "ADD COLUMN IF NOT EXISTS", "BOOLEAN NOT NULL DEFAULT false", "guard_due"
	}
	return `
ALTER TABLE owners ` + add + ` starts_blocked TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ` + add + ` guard_due ` + yes + `;
CREATE INDEX IF NOT EXISTS sandboxes_guard_due ON sandboxes (id) WHERE ` + due + ` AND deleted_at IS NULL;
CREATE TABLE IF NOT EXISTS owner_starts (
    sandbox_id TEXT PRIMARY KEY,
    owner_id   TEXT NOT NULL,
    at         ` + at + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS owner_starts_owner ON owner_starts (owner_id, at);
CREATE TABLE IF NOT EXISTS owner_requests (
    owner_id   TEXT NOT NULL,
    replica_id TEXT NOT NULL,
    open       INTEGER NOT NULL,
    PRIMARY KEY (owner_id, replica_id)
)
`
}

// startsLeft returns why o can't start n more: a *LimitError, or what went wrong.
// The caller holds the lock of the owner.
func (s *SQL) startsLeft(ctx context.Context, tx *sql.Tx, o *Owner, n int, now time.Time) error {
	if o == nil || o.Limits.MaxStarts == nil {
		return nil
	}
	return checkStarts(o.Limits.MaxStarts, n, now, func(skip int) (*time.Time, error) {
		var at any
		err := tx.QueryRowContext(ctx, s.rebind("SELECT at FROM owner_starts WHERE owner_id = ? ORDER BY at DESC LIMIT 1 OFFSET ?"), o.ID, skip).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return scanTimePtr(at), err
	}, func(from time.Time) (n int, err error) {
		err = tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM owner_starts WHERE owner_id = ? AND at > ?"), o.ID, s.timeArg(from)).Scan(&n)
		return n, err
	})
}

// addStarts checks and notes that sbs start. The caller holds the lock of the
// owner.
func (s *SQL) addStarts(ctx context.Context, tx *sql.Tx, o *Owner, sbs []Sandbox, now time.Time) error {
	if o == nil || o.Limits.MaxStarts == nil {
		return nil
	}
	if err := s.startsLeft(ctx, tx, o, len(sbs), now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM owner_starts WHERE owner_id = ? AND at < ?"), o.ID, s.timeArg(startsKept(now))); err != nil {
		return err
	}
	for _, sb := range sbs {
		// One that waited may have been tried before.
		if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO owner_starts (sandbox_id, owner_id, at) VALUES (?, ?, ?) ON CONFLICT (sandbox_id) DO UPDATE SET at = excluded.at"),
			sb.ID, o.ID, s.timeArg(now)); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQL) StartsOfOwner(ctx context.Context, ownerID string, now time.Time) (u proto.StartsInUse, err error) {
	from := s.timeArg(startsKept(now))
	err = s.queryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN at > ? THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN at > ? THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN at >= ? THEN 1 ELSE 0 END), 0)
		FROM owner_starts WHERE owner_id = ? AND at >= ?`,
		s.timeArg(now.Add(-time.Minute)), s.timeArg(now.Add(-time.Hour)), s.timeArg(today(now)), ownerID, from).Scan(&u.Minute, &u.Hour, &u.Day)
	return u, err
}

const forgetStart = "DELETE FROM owner_starts WHERE sandbox_id = ?"

func (s *SQL) ForgetStarts(ctx context.Context, sandboxIDs ...string) error {
	var errs []error
	for _, id := range sandboxIDs {
		_, err := s.exec(ctx, forgetStart, id)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *SQL) SetRequests(ctx context.Context, ownerID, replicaID string, n, limit int, liveAfter time.Time) (ok bool, err error) {
	write := func(db interface {
		ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	}) error {
		if n == 0 {
			_, err := db.ExecContext(ctx, s.rebind("DELETE FROM owner_requests WHERE owner_id = ? AND replica_id = ?"), ownerID, replicaID)
			return err
		}
		_, err := db.ExecContext(ctx, s.rebind("INSERT INTO owner_requests (owner_id, replica_id, open) VALUES (?, ?, ?) ON CONFLICT (owner_id, replica_id) DO UPDATE SET open = excluded.open"),
			ownerID, replicaID, n)
		return err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if ok = true; limit >= 0 {
			// A lock of its own: it doesn't hold up creates, nor they it.
			if err := s.txLock(ctx, tx, "requests/"+ownerID); err != nil {
				return err
			}
			var others int
			if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COALESCE(SUM(q.open), 0) FROM owner_requests q JOIN replicas r ON r.id = q.replica_id
				WHERE q.owner_id = ? AND q.replica_id <> ? AND r.heartbeat_at >= ?`), ownerID, replicaID, s.timeArg(liveAfter)).Scan(&others); err != nil {
				return err
			}
			if ok = others+n <= limit; !ok {
				return nil
			}
		}
		return write(tx)
	})
	return ok && err == nil, err
}

func (s *SQL) guardDue() string {
	if s.pg {
		return "guard_due"
	}
	return "guard_due = 1"
}

func (s *SQL) ListGuardDue(ctx context.Context) ([]Sandbox, error) {
	return s.sandboxes(ctx, "SELECT "+selectSandboxCols+" FROM sandboxes WHERE "+s.guardDue()+" AND deleted_at IS NULL AND state NOT IN ('lost', 'error')")
}

// guardChanged has the nodes of an owner's sandboxes told what holds now. The
// caller holds the lock of the owner.
func (s *SQL) guardChanged(ctx context.Context, tx *sql.Tx, ownerID string) error {
	_, err := tx.ExecContext(ctx, s.rebind("UPDATE sandboxes SET guard_due = ? WHERE "+s.byID("owner_id = ? AND deleted_at IS NULL")), s.boolArg(true), ownerID)
	return err
}

func (s *SQL) MarkGuarded(ctx context.Context, id, nodeID string, g proto.NodeGuard) error {
	sb, err := s.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	stale := false
	err = s.ownerTx(ctx, sb.OwnerID, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, ownerLock(sb.OwnerID)); err != nil {
			return err
		}
		o, err := s.decided(ctx, tx, sb.OwnerID)
		if err != nil {
			return err
		}
		stale = g.IdlePauseSec == nil || guardText(o.Guard()) != guardText(ofOwner(g))
		if !stale {
			err = affected(tx.ExecContext(ctx, s.rebind("UPDATE sandboxes SET guard_due = ? WHERE id = ? AND node_id = ? AND idle_pause_sec = ? AND deleted_at IS NULL"), s.boolArg(false), id, nodeID, *g.IdlePauseSec))
			if stale = errors.Is(err, ErrNotFound); !stale {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, s.rebind("UPDATE sandboxes SET guard_due = ? WHERE id = ? AND guard_due = ? AND deleted_at IS NULL"), s.boolArg(true), id, s.boolArg(false))
		return err
	})
	if err == nil && stale {
		return ErrConflict
	}
	return err
}

// ownerCPUSchema is migration 35.
func ownerCPUSchema(pg bool) string {
	add := "ADD COLUMN"
	if pg {
		add = "ADD COLUMN IF NOT EXISTS"
	}
	return "ALTER TABLE owners " + add + " cpu TEXT NOT NULL DEFAULT ''"
}

func (s *SQL) LimitCPU(ctx context.Context, ownerID string, at, until time.Time) error {
	_, err := s.changeOwner(ctx, ownerID, time.Now().UTC(), func(_ *sql.Tx, o *Owner) error {
		if !o.limitCPU(at, until) {
			return errUnchanged
		}
		return nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

func (s *SQL) LiftCPU(ctx context.Context, ownerID string, at time.Time) (Owner, error) {
	if _, err := s.GetOwner(ctx, ownerID); err != nil {
		return Owner{}, err
	}
	o, err := s.changeOwner(ctx, ownerID, at.UTC(), func(_ *sql.Tx, o *Owner) error {
		if !o.liftCPU(at) {
			return errUnchanged
		}
		return nil
	})
	if errors.Is(err, errUnchanged) {
		return s.GetOwner(ctx, ownerID)
	}
	return o, err
}

// textOr is how a column of owners has v, "" for nil.
func textOr[T any](v *T) (string, error) {
	if v == nil {
		return "", nil
	}
	t, err := json.Marshal(v)
	return string(t), err
}

func parseOr[T any](t string) (*T, error) {
	if t == "" {
		return nil, nil
	}
	var v T
	err := json.Unmarshal([]byte(t), &v)
	return &v, err
}

// blockedOr is b, or nil when it says nothing.
func blockedOr(b proto.StartsBlocked) *proto.StartsBlocked {
	if cmp.Or(b.Code, b.Message, b.URL) == "" {
		return nil
	}
	return &b
}

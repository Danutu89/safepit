package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Event is something that happened, as a service that follows all owners reads
// it. The methods of the store that take events write them together with their
// change, or not at all. Without an admin token nobody can read any, so then
// none is written.
type Event struct {
	// Cursor is given by the store: later events have a higher one, and nothing
	// comes behind one that was read.
	Cursor    int64  `json:"cursor"`
	ID        string `json:"id"`
	Type      string `json:"type"`
	OwnerID   string `json:"owner_id"`
	SandboxID string `json:"sandbox_id,omitempty"`
	// State is that of the sandbox after the event, "" when it isn't about that.
	State string    `json:"state,omitempty"`
	At    time.Time `json:"at"`
	Data  string    `json:"data"` // JSON the store does not look into
}

// EventQuery asks for the events after the one with the cursor After, or from
// the oldest when it is negative.
type EventQuery struct {
	After   int64
	OwnerID string   // "" = any
	Types   []string // none = all
	Limit   int
}

// EventPage is a part of the stream. Whoever goes on from Cursor misses nothing
// and reads nothing twice.
type EventPage struct {
	Events []Event
	Cursor int64
	More   bool
}

// ErrCursorExpired: events after this cursor are deleted, or it was never given
// out by this store.
var ErrCursorExpired = errors.New("store: events after this cursor are gone")

// EventStore keeps the events.
type EventStore interface {
	// EventsOn tells whether events are written.
	EventsOn(ctx context.Context) (bool, error)
	// AddNodeEvents adds what a node says about its sandboxes, in this order.
	// What it said before is left out, and so is what it says of a sandbox that
	// is not live on it.
	AddNodeEvents(ctx context.Context, nodeID string, evs []Event) error
	// AddMissedEvent adds ev, of the live sandbox sb on its node, unless there
	// was an event of it since sb was read.
	AddMissedEvent(ctx context.Context, sb Sandbox, ev Event) (bool, error)
	// ListEvents may return ErrCursorExpired.
	ListEvents(ctx context.Context, q EventQuery) (EventPage, error)
	// LastEvent is the cursor to go on from for what comes next.
	LastEvent(ctx context.Context) (int64, error)
	// PruneEvents deletes the events from before the given time.
	PruneEvents(ctx context.Context, before time.Time) (int64, error)
}

// toldState are the states in which a node may speak of a sandbox: before, it
// isn't one yet, and after, nothing happens to it any more.
var toldStates = []string{"running", "paused", "hibernated"}

// ---- memory ----

// memoryEvents is how many events Memory keeps: it writes all it has with every
// change.
const memoryEvents = 10_000

// addEvents adds evs; the caller holds mu and persists.
func (m *Memory) addEvents(evs ...Event) {
	if len(m.data.AdminTokens) == 0 {
		return
	}
	for _, ev := range evs {
		if slices.ContainsFunc(m.data.Events, func(o Event) bool { return o.ID == ev.ID }) {
			continue
		}
		m.data.EventLast++
		ev.Cursor = m.data.EventLast
		m.data.Events = append(m.data.Events, ev)
		if sb, ok := m.data.Sandboxes[ev.SandboxID]; ok && ev.State != "" {
			sb.ToldState, sb.ToldAt = ev.State, ev.Cursor
			m.data.Sandboxes[sb.ID] = sb
		}
	}
	if over := len(m.data.Events) - memoryEvents; over > 0 {
		m.dropEvents(over)
	}
}

// dropEvents deletes the n oldest.
func (m *Memory) dropEvents(n int) {
	m.data.EventsPruned = m.data.Events[n-1].Cursor
	m.data.Events = slices.Delete(m.data.Events, 0, n)
}

func (m *Memory) EventsOn(ctx context.Context) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.data.AdminTokens) > 0, nil
}

func (m *Memory) AddNodeEvents(ctx context.Context, nodeID string, evs []Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := m.data.EventLast
	for _, ev := range evs {
		if sb, ok := m.data.Sandboxes[ev.SandboxID]; ok && sb.speaksFor(nodeID) {
			m.addEvents(ev)
		}
	}
	if m.data.EventLast == last {
		return nil
	}
	return m.persist()
}

func (sb Sandbox) speaksFor(nodeID string) bool {
	return sb.DeletedAt == nil && sb.NodeID == nodeID && slices.Contains(toldStates, sb.State)
}

func (m *Memory) AddMissedEvent(ctx context.Context, sb Sandbox, ev Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.data.Sandboxes[sb.ID]
	if !ok || !cur.speaksFor(sb.NodeID) || cur.ToldAt != sb.ToldAt || len(m.data.AdminTokens) == 0 {
		return false, nil
	}
	m.addEvents(ev)
	return true, m.persist()
}

func (m *Memory) LastEvent(ctx context.Context) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.data.EventLast, nil
}

func (m *Memory) ListEvents(ctx context.Context, q EventQuery) (EventPage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if q.After < 0 {
		q.After = m.data.EventsPruned
	}
	if q.After < m.data.EventsPruned || q.After > m.data.EventLast {
		return EventPage{}, ErrCursorExpired
	}
	out := []Event{}
	for _, ev := range m.data.Events {
		if ev.Cursor > q.After && (q.OwnerID == "" || ev.OwnerID == q.OwnerID) && (len(q.Types) == 0 || slices.Contains(q.Types, ev.Type)) {
			if out = append(out, ev); len(out) > q.Limit {
				break
			}
		}
	}
	return q.page(out, m.data.EventLast), nil
}

// page is the answer to q with evs, one more than it asked for if there are
// more, out of those up to last.
func (q EventQuery) page(evs []Event, last int64) EventPage {
	if len(evs) > q.Limit {
		evs = evs[:q.Limit]
		return EventPage{Events: evs, Cursor: evs[q.Limit-1].Cursor, More: true}
	}
	return EventPage{Events: evs, Cursor: last}
}

func (m *Memory) PruneEvents(ctx context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := oldEvents(m.data.Events, before)
	if n == 0 {
		return 0, nil
	}
	m.dropEvents(n)
	return int64(n), m.persist()
}

// oldEvents counts the events of evs that come before the first one that isn't
// from before the given time.
func oldEvents(evs []Event, before time.Time) int {
	if n := slices.IndexFunc(evs, func(ev Event) bool { return !ev.At.Before(before) }); n >= 0 {
		return n
	}
	return len(evs)
}

// ---- SQL ----

// eventsSchema is migration 25. The one row of event_stream has the last cursor
// that was given out and the last one whose event is deleted. Who adds events
// changes it, and so holds it until the commit: they are in the order of their
// cursors for everyone who reads, and no cursor up to last is still to come.
// All who add events wait for that row, so on Postgres nobody may hold it while
// something goes over the network: see changeOnce and addEventsOnce.
func eventsSchema(pg bool) string {
	at, add := "INTEGER", "ADD COLUMN"
	if pg {
		at, add = "TIMESTAMPTZ", "ADD COLUMN IF NOT EXISTS"
	}
	return `
CREATE TABLE IF NOT EXISTS event_stream (
    id     INTEGER PRIMARY KEY CHECK (id = 1),
    last   BIGINT NOT NULL,
    pruned BIGINT NOT NULL
);
INSERT INTO event_stream (id, last, pruned) VALUES (1, 0, 0) ON CONFLICT (id) DO NOTHING;
CREATE TABLE IF NOT EXISTS events (
    seq        BIGINT PRIMARY KEY,
    id         TEXT NOT NULL UNIQUE,
    type       TEXT NOT NULL,
    owner_id   TEXT NOT NULL,
    sandbox_id TEXT NOT NULL,
    state      TEXT NOT NULL,
    at         ` + at + ` NOT NULL,
    data       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_owner ON events (owner_id, seq);
ALTER TABLE sandboxes ` + add + ` told_state TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ` + add + ` told_at BIGINT NOT NULL DEFAULT 0
`
}

const eventCols = "seq, id, type, owner_id, sandbox_id, state, at, data"

// addEvents adds evs as the last thing that tx does: until its commit everybody
// else who adds events waits.
func (s *SQL) addEvents(ctx context.Context, tx *sql.Tx, evs ...Event) error {
	if len(evs) == 0 {
		return nil
	}
	if s.pg {
		return s.addEventsOnce(ctx, tx, evs)
	}
	var last int64
	err := tx.QueryRowContext(ctx, s.rebind("UPDATE event_stream SET last = last + ? WHERE EXISTS (SELECT 1 FROM admin_tokens) RETURNING last"), len(evs)).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	last -= int64(len(evs))
	told := map[string]Event{}
	for i := range evs {
		last++
		evs[i].Cursor = last
		if ev := evs[i]; ev.SandboxID != "" && ev.State != "" {
			told[ev.SandboxID] = ev
		}
	}
	if err := s.writeEvents(ctx, tx, evs); err != nil {
		return err
	}
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(told)), 100) {
		var args []any
		for _, id := range ids {
			args = append(args, id, told[id].State, told[id].Cursor)
		}
		if _, err := tx.ExecContext(ctx, s.rebind("WITH told (id, state, cursor) AS (VALUES (CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS BIGINT))"+strings.Repeat(", (?, ?, ?)", len(ids)-1)+
			") UPDATE sandboxes SET told_state = told.state, told_at = told.cursor FROM told WHERE sandboxes.id = told.id"), args...); err != nil {
			return err
		}
	}
	return nil
}

// eventRows are evs as rows of a query on Postgres, numbered from 1 in i. Its
// text is the same for any number of them, so each connection prepares it once.
const eventRows = `unnest(CAST(? AS TEXT[]), CAST(? AS TEXT[]), CAST(? AS TEXT[]), CAST(? AS TEXT[]), CAST(? AS TEXT[]), CAST(? AS TIMESTAMPTZ[]), CAST(? AS TEXT[]))
	WITH ORDINALITY AS v (id, type, owner_id, sandbox_id, state, at, data, i)`

func eventRowArgs(evs []Event) []any {
	n := len(evs)
	ids, types, owners, sandboxes, states, data := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	at := make([]time.Time, n)
	for i, ev := range evs {
		ids[i], types[i], owners[i], sandboxes[i], states[i], at[i], data[i] = ev.ID, ev.Type, ev.OwnerID, ev.SandboxID, ev.State, ev.At.UTC(), ev.Data
	}
	return []any{ids, types, owners, sandboxes, states, at, data}
}

// numbered gives evs the last cursors up to last.
func numbered(evs []Event, last int64) {
	for i := range evs {
		evs[i].Cursor = last - int64(len(evs)-1-i)
	}
}

// addEventsOnce is addEvents on Postgres, in one statement: the row of
// event_stream is held for that and the commit.
func (s *SQL) addEventsOnce(ctx context.Context, tx *sql.Tx, evs []Event) error {
	n := len(evs)
	var last int64
	err := tx.QueryRowContext(ctx, s.rebind(`WITH stream AS (
		UPDATE event_stream SET last = last + CAST(? AS BIGINT) WHERE EXISTS (SELECT 1 FROM admin_tokens) RETURNING last - CAST(? AS BIGINT) AS before, last
	), added AS (SELECT * FROM `+eventRows+`), written AS (
		INSERT INTO events (`+eventCols+`) SELECT before + i, id, type, owner_id, sandbox_id, state, at, data FROM stream, added ON CONFLICT DO NOTHING
	), told AS (
		UPDATE sandboxes SET told_state = t.state, told_at = before + t.i
		FROM stream, (SELECT DISTINCT ON (sandbox_id) sandbox_id, state, i FROM added WHERE sandbox_id <> '' AND state <> '' ORDER BY sandbox_id, i DESC) t
		WHERE sandboxes.id = t.sandbox_id
	) SELECT last FROM stream`), append([]any{n, n}, eventRowArgs(evs)...)...).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	numbered(evs, last)
	return nil
}

// sandboxUpdate is an UPDATE of one sandbox.
type sandboxUpdate struct {
	id      string
	set     string // with a ? for each of setArgs, and no column without its table that isn't of sandboxes
	setArgs []any
	and     string // a condition besides the id and that it is not deleted, or ""
	andArgs []any
}

func (u sandboxUpdate) where() (string, []any) {
	where := "id = ? AND deleted_at IS NULL"
	if u.and != "" {
		where += " AND " + u.and
	}
	return where, append([]any{u.id}, u.andArgs...)
}

func (u sandboxUpdate) query() (string, []any) {
	where, args := u.where()
	return "UPDATE sandboxes SET " + u.set + " WHERE " + where, slices.Concat(u.setArgs, args)
}

// changeSandbox does u and adds evs, or answers ErrNotFound when u changed
// nothing.
func (s *SQL) changeSandbox(ctx context.Context, u sandboxUpdate, evs []Event) error {
	q, args := u.query()
	if len(evs) == 0 {
		return affected(s.exec(ctx, q, args...))
	}
	if s.pg && !slices.ContainsFunc(evs, func(ev Event) bool { return ev.State != "" && ev.SandboxID != "" && ev.SandboxID != u.id }) {
		return s.changeOnce(ctx, u, evs)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := affected(tx.ExecContext(ctx, s.rebind(q), args...)); err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
}

// changeOnce is changeSandbox on Postgres for events of that sandbox. It is one
// statement and its own transaction, so nothing goes over the network while it
// holds the row of event_stream. It takes the row of the sandbox before that
// one, as all who add events do: who waits for a sandbox holds nobody else up.
//
// Each part sees the tables as they were at the beginning, but for the rows it
// had to wait for: those Postgres reads again, with the conditions on them.
func (s *SQL) changeOnce(ctx context.Context, u sandboxUpdate, evs []Event) error {
	where, args := u.where()
	n := len(evs)
	args = append(args, n, n)
	args = append(args, eventRowArgs(evs)...)
	args = append(args, u.setArgs...)
	told := ""
	for i := n - 1; i >= 0; i-- {
		if ev := evs[i]; ev.State != "" && ev.SandboxID != "" {
			told = ", told_state = CASE WHEN before IS NULL THEN told_state ELSE CAST(? AS TEXT) END, told_at = COALESCE(before + CAST(? AS BIGINT), told_at)"
			args = append(args, ev.State, i+1)
			break
		}
	}
	var changed int
	var last int64
	err := s.writeRow(ctx, `WITH held AS (SELECT id AS held_id FROM sandboxes WHERE `+where+` FOR UPDATE), stream AS (
		UPDATE event_stream SET last = last + CAST(? AS BIGINT) WHERE EXISTS (SELECT 1 FROM held) AND EXISTS (SELECT 1 FROM admin_tokens)
		RETURNING last - CAST(? AS BIGINT) AS before, last
	), written AS (
		INSERT INTO events (`+eventCols+`) SELECT before + i, id, type, owner_id, sandbox_id, state, at, data FROM stream, `+eventRows+` ON CONFLICT DO NOTHING
	), changed AS (
		UPDATE sandboxes SET `+u.set+told+` FROM held LEFT JOIN stream ON TRUE WHERE id = held_id RETURNING 1
	) SELECT (SELECT COUNT(*) FROM changed), COALESCE((SELECT last FROM stream), 0)`, args...).Scan(&changed, &last)
	if err != nil {
		return err
	}
	if changed == 0 {
		return ErrNotFound
	}
	if last > 0 {
		numbered(evs, last)
	}
	return nil
}

// writeEvents inserts evs, which have their cursors. One that is there stays: a
// commit whose answer got lost is tried again.
func (s *SQL) writeEvents(ctx context.Context, tx *sql.Tx, evs []Event) error {
	for part := range slices.Chunk(evs, 100) {
		var args []any
		for _, ev := range part {
			args = append(args, ev.Cursor, ev.ID, ev.Type, ev.OwnerID, ev.SandboxID, ev.State, s.timeArg(ev.At), ev.Data)
		}
		rows := strings.TrimSuffix(strings.Repeat("(?, ?, ?, ?, ?, ?, ?, ?), ", len(part)), ", ")
		if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO events ("+eventCols+") VALUES "+rows+" ON CONFLICT DO NOTHING"), args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQL) EventsOn(ctx context.Context) (on bool, err error) {
	var n int
	err = s.queryRow(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM admin_tokens LIMIT 1) t").Scan(&n)
	return n > 0, err
}

func (s *SQL) AddNodeEvents(ctx context.Context, nodeID string, evs []Event) error {
	if len(evs) == 0 {
		return nil
	}
	var sandboxes, ids []any
	for _, ev := range evs {
		ids = append(ids, ev.ID)
		if !slices.Contains(sandboxes, any(ev.SandboxID)) {
			sandboxes = append(sandboxes, ev.SandboxID)
		}
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		// With their rows held none of them ends before the commit.
		live, err := s.stringsTx(ctx, tx, "SELECT id FROM sandboxes WHERE id IN ("+marks(len(sandboxes))+") AND "+s.speaks()+" ORDER BY id"+s.forUpdate(),
			append(sandboxes, nodeID)...)
		if err != nil || len(live) == 0 {
			return err
		}
		before, err := s.stringsTx(ctx, tx, "SELECT id FROM events WHERE id IN ("+marks(len(ids))+")", ids...)
		if err != nil {
			return err
		}
		return s.addEvents(ctx, tx, slices.DeleteFunc(slices.Clone(evs), func(ev Event) bool {
			if !slices.Contains(live, ev.SandboxID) || slices.Contains(before, ev.ID) {
				return true
			}
			before = append(before, ev.ID) // it may be in evs twice
			return false
		})...)
	})
}

// speaks is the condition of Sandbox.speaksFor, whose argument is the node.
func (s *SQL) speaks() string {
	return "node_id = ? AND deleted_at IS NULL AND state IN ('" + strings.Join(toldStates, "', '") + "')"
}

func (s *SQL) forUpdate() string {
	if s.pg {
		return " FOR UPDATE"
	}
	return ""
}

// byID is the condition where of an UPDATE of many sandboxes, for one that takes
// their rows in the order of their ids. Whoever holds several must take them so:
// AddNodeEvents holds those of a whole request.
func (s *SQL) byID(where string) string {
	if !s.pg {
		return where
	}
	return "id IN (SELECT id FROM sandboxes WHERE " + where + " ORDER BY id FOR UPDATE)"
}

func (s *SQL) stringsTx(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *SQL) AddMissedEvent(ctx context.Context, sb Sandbox, ev Event) (added bool, err error) {
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		added = false
		l, err := s.stringsTx(ctx, tx, "SELECT id FROM sandboxes WHERE id = ? AND told_at = ? AND "+s.speaks()+s.forUpdate(), sb.ID, sb.ToldAt, sb.NodeID)
		if err != nil || len(l) == 0 {
			return err
		}
		one := []Event{ev}
		err = s.addEvents(ctx, tx, one...)
		added = err == nil && one[0].Cursor > 0
		return err
	})
	return added && err == nil, err
}

func (s *SQL) eventStream(ctx context.Context) (last, pruned int64, err error) {
	err = s.queryRow(ctx, "SELECT last, pruned FROM event_stream").Scan(&last, &pruned)
	return last, pruned, err
}

func (s *SQL) LastEvent(ctx context.Context) (int64, error) {
	last, _, err := s.eventStream(ctx)
	return last, err
}

func (s *SQL) ListEvents(ctx context.Context, q EventQuery) (EventPage, error) {
	oldest := q.After < 0
	for {
		last, pruned, err := s.eventStream(ctx)
		if err != nil {
			return EventPage{}, err
		}
		if oldest {
			q.After = pruned
		}
		if q.After < pruned || q.After > last {
			return EventPage{}, ErrCursorExpired
		}
		if q.After == last {
			return q.page([]Event{}, last), nil
		}
		evs, err := s.eventsUpTo(ctx, q, last)
		if err != nil {
			return EventPage{}, err
		}
		// After the rows: PruneEvents writes this before it deletes any.
		_, pruned, err = s.eventStream(ctx)
		if err != nil {
			return EventPage{}, err
		}
		if q.After >= pruned {
			return q.page(evs, last), nil
		}
		if !oldest {
			return EventPage{}, ErrCursorExpired
		}
	}
}

// eventsUpTo returns the first q.Limit+1 events up to the cursor last.
func (s *SQL) eventsUpTo(ctx context.Context, q EventQuery, last int64) ([]Event, error) {
	where, args := "seq > ? AND seq <= ?", []any{q.After, last}
	if q.OwnerID != "" {
		where, args = where+" AND owner_id = ?", append(args, q.OwnerID)
	}
	if len(q.Types) > 0 {
		where += " AND type IN (" + marks(len(q.Types)) + ")"
		for _, t := range q.Types {
			args = append(args, t)
		}
	}
	rows, err := s.query(ctx, "SELECT "+eventCols+" FROM events WHERE "+where+" ORDER BY seq LIMIT ?", append(args, q.Limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		var at any
		if err := rows.Scan(&ev.Cursor, &ev.ID, &ev.Type, &ev.OwnerID, &ev.SandboxID, &ev.State, &at, &ev.Data); err != nil {
			return nil, err
		}
		ev.At = scanTime(at)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *SQL) PruneEvents(ctx context.Context, before time.Time) (int64, error) {
	var gone int64
	for {
		start := time.Now()
		last, pruned, err := s.eventStream(ctx)
		if err != nil {
			return gone, err
		}
		evs, err := s.eventsUpTo(ctx, EventQuery{After: pruned, Limit: historyStep - 1}, last)
		if err != nil {
			return gone, err
		}
		n := oldEvents(evs, before)
		if n == 0 {
			return gone, nil
		}
		to := evs[n-1].Cursor
		if _, err := s.exec(ctx, "UPDATE event_stream SET pruned = ? WHERE pruned < ?", to, to); err != nil {
			return gone, err
		}
		done, err := s.pruned(ctx, "DELETE FROM events WHERE seq <= ?", to)
		gone += done
		if err != nil {
			return gone, fmt.Errorf("delete events: %w", err)
		}
		if n < historyStep {
			return gone, nil
		}
		if err := yield(ctx, time.Since(start)); err != nil {
			return gone, err
		}
	}
}

package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// UsageGrace is how long after its end an hour of usage still changes.
const UsageGrace = 24 * time.Hour

// usageMargin is how much earlier the writers stop adding to an hour than the
// readers call it final: for a slow transaction, and for replicas whose clocks
// differ.
const usageMargin = 10 * time.Minute

// UsageFinalBefore is the end of the last hour that doesn't change any more.
func UsageFinalBefore(now time.Time) time.Time {
	return now.UTC().Add(-UsageGrace).Truncate(time.Hour)
}

// UsageTotal is how much a sandbox used within an hour in one size, as its node
// counted it so far. Totals only grow: telling the store again, late or in
// another order changes nothing.
type UsageTotal struct {
	SandboxID string
	Hour      time.Time
	VCPUs     int
	MemoryMiB int
	Used
}

// Used is a running time and the traffic of the egress proxy.
type Used struct {
	ActiveMs int64 `json:"active_ms"`
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
}

func (u Used) over(o Used) Used {
	return Used{max(u.ActiveMs-o.ActiveMs, 0), max(u.BytesIn-o.BytesIn, 0), max(u.BytesOut-o.BytesOut, 0)}
}

func (u Used) plus(o Used) Used {
	return Used{u.ActiveMs + o.ActiveMs, u.BytesIn + o.BytesIn, u.BytesOut + o.BytesOut}
}

// SandboxUsed is what one sandbox used in all.
type SandboxUsed struct {
	Used
	At time.Time // of the last report that changed it; zero without any
}

// UsageQuery asks for the usage of the full hours from From to To.
type UsageQuery struct {
	From, To         time.Time
	Owner, SandboxID string
	BySandbox        bool
	Per              time.Duration // an hour, a day, or 0 for the whole period
	Limit            int
	// After is the last item of the page before.
	After *UsageItem
	// Now is until when the disks count that are still there, zero for the time
	// of the question.
	Now time.Time
}

// UsageItem is the sum of what UsageQuery didn't split.
type UsageItem struct {
	OwnerID   string
	SandboxID string    // with BySandbox
	Start     time.Time // with Per
	Used
	VCPUMs       int64
	MemoryMiBSec int64
	DiskMiBSec   int64 // see disk_usage.go
	OwnNode      bool  // of sandboxes on nodes of their owner
}

func (q UsageQuery) now() time.Time {
	if q.Now.IsZero() {
		return time.Now()
	}
	return q.Now
}

// UsagePrunedError answers a question about hours that were deleted.
type UsagePrunedError struct{ KeptFrom time.Time }

func (e *UsagePrunedError) Error() string {
	return "usage is kept from " + e.KeptFrom.Format(time.RFC3339)
}

// UsageSource is who counted.
type UsageSource struct {
	// Name is that of the count: another one of the same node begins at zero.
	Name string
	// OwnNode is the id of the node when it belongs to an owner. It may be
	// anything that such a node says, so only its own sandboxes count, and only
	// in maxOwnSizes per hour.
	OwnNode string
}

// maxOwnSizes is how many sizes of a sandbox count within an hour on a node of
// its owner: each is a row.
const maxOwnSizes = 24

// UsageStore keeps how long sandboxes ran.
type UsageStore interface {
	// AddUsage records the totals that a node counted. What belongs to an hour that is
	// final, or to one that isn't there yet, goes to the nearest one that may
	// change. Sandboxes that the store doesn't have are left out.
	AddUsage(ctx context.Context, from UsageSource, totals []UsageTotal, now time.Time) error
	// SumUsage answers q in the order of owner, sandbox and start, or with an
	// UsagePrunedError.
	SumUsage(ctx context.Context, q UsageQuery) ([]UsageItem, error)
	UsageOfSandbox(ctx context.Context, id string) (SandboxUsed, error)
}

var (
	_ UsageStore = (*SQL)(nil)
	_ UsageStore = (*Memory)(nil)
)

// usageKeptFrom is the setting with the first hour that PruneHistory left.
const usageKeptFrom = "usage_kept_from"

// usageRow is what one source said of a sandbox in an hour, and what counts for
// that hour. They differ when the report came after the hour was final.
type usageRow struct {
	Sandbox   string    `json:"sandbox_id"`
	Hour      int64     `json:"hour"` // since 1970
	Source    string    `json:"source"`
	VCPUs     int       `json:"vcpus"`
	MemoryMiB int       `json:"memory_mib"`
	Owner     string    `json:"owner_id"`
	Said      Used      `json:"said"`
	Counted   Used      `json:"counted"`
	At        time.Time `json:"at"`
	OwnNode   bool      `json:"own_node,omitempty"`
}

type usageKey struct {
	sandbox          string
	hour             int64
	source           string
	vcpus, memoryMiB int
}

func (r usageRow) key() usageKey {
	return usageKey{r.Sandbox, r.Hour, r.Source, r.VCPUs, r.MemoryMiB}
}

func hourOf(t time.Time) int64 { return t.Unix() / 3600 }

func hourTime(h int64) time.Time { return time.Unix(h*3600, 0).UTC() }

// openHours are the first and the last hour that may change at now.
func openHours(now time.Time) (first, last int64) {
	return hourOf(now.Add(usageMargin - UsageGrace)), hourOf(now)
}

// addUsage returns the rows that totals change. rows are those there are now,
// for the same source, sandboxes and usageHours.
func addUsage(rows map[usageKey]usageRow, from UsageSource, totals []UsageTotal, owners map[string]string, now time.Time) []usageRow {
	first, last := openHours(now)
	changed := map[usageKey]bool{}
	type sandboxHour struct {
		sandbox string
		hour    int64
	}
	sizes := map[sandboxHour]int{}
	if from.OwnNode != "" {
		for k := range rows {
			if k.source == from.Name {
				sizes[sandboxHour{k.sandbox, k.hour}]++
			}
		}
	}
	for _, t := range totals {
		owner, ok := owners[t.SandboxID]
		if !ok {
			continue
		}
		r := usageRow{Sandbox: t.SandboxID, Hour: hourOf(t.Hour), Source: from.Name, VCPUs: t.VCPUs, MemoryMiB: t.MemoryMiB, Owner: owner, OwnNode: from.OwnNode != ""}
		row := func() usageRow {
			if has, ok := rows[r.key()]; ok {
				return has
			}
			return r
		}
		said := row()
		more := t.Used.over(said.Said)
		if more == (Used{}) {
			continue
		}
		if _, there := rows[said.key()]; !there && from.OwnNode != "" {
			at := sandboxHour{said.Sandbox, said.Hour}
			if sizes[at] >= maxOwnSizes {
				continue
			}
			sizes[at]++
		}
		said.Said, said.At = said.Said.plus(more), now
		rows[said.key()], changed[said.key()] = said, true
		r.Hour = min(max(r.Hour, first), last)
		counted := row()
		counted.Counted, counted.At = counted.Counted.plus(more), now
		rows[counted.key()], changed[counted.key()] = counted, true
	}
	out := make([]usageRow, 0, len(changed))
	for k := range changed {
		out = append(out, rows[k])
	}
	return out
}

// usageHours are the hours of the rows that totals can change.
func usageHours(totals []UsageTotal, now time.Time) []int64 {
	first, last := openHours(now)
	hours := []int64{first, last}
	for _, t := range totals {
		hours = append(hours, hourOf(t.Hour))
	}
	slices.Sort(hours)
	return slices.Compact(hours)
}

// ---- memory ----

func (m *Memory) AddUsage(ctx context.Context, from UsageSource, totals []UsageTotal, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	owners := map[string]string{}
	for _, t := range totals {
		if sb, ok := m.data.Sandboxes[t.SandboxID]; ok && (from.OwnNode == "" || sb.NodeID == from.OwnNode) {
			owners[sb.ID] = sb.OwnerID
		}
	}
	rows := map[usageKey]usageRow{}
	for _, r := range m.data.UsageHours {
		rows[r.key()] = r
	}
	if len(addUsage(rows, from, totals, owners, now.UTC())) == 0 {
		return nil
	}
	m.data.UsageHours = slices.SortedFunc(maps.Values(rows), func(a, b usageRow) int {
		return cmp.Or(cmp.Compare(a.Hour, b.Hour), cmp.Compare(a.Sandbox, b.Sandbox), cmp.Compare(a.Source, b.Source),
			cmp.Compare(a.VCPUs, b.VCPUs), cmp.Compare(a.MemoryMiB, b.MemoryMiB))
	})
	return m.persist()
}

func (m *Memory) SumUsage(ctx context.Context, q UsageQuery) ([]UsageItem, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if from := m.data.UsageKeptFrom; hourOf(q.From) < from {
		return nil, &UsagePrunedError{hourTime(from)}
	}
	type key struct {
		owner, sandbox string
		start          int64
		own            bool
	}
	sums := map[key]*UsageItem{}
	for _, r := range m.data.UsageHours {
		if r.Hour < hourOf(q.From) || r.Hour >= hourOf(q.To) || r.Counted == (Used{}) ||
			q.Owner != "" && r.Owner != q.Owner || q.SandboxID != "" && r.Sandbox != q.SandboxID {
			continue
		}
		k := key{owner: r.Owner, own: r.OwnNode}
		it := UsageItem{OwnerID: r.Owner, OwnNode: r.OwnNode}
		if q.BySandbox {
			k.sandbox, it.SandboxID = r.Sandbox, r.Sandbox
		}
		if per := int64(q.Per / time.Hour); per > 0 {
			k.start = r.Hour / per * per
			it.Start = hourTime(k.start)
		}
		if sums[k] == nil {
			sums[k] = &it
		}
		s := sums[k]
		s.Used = s.Used.plus(r.Counted)
		s.VCPUMs += r.Counted.ActiveMs * int64(r.VCPUs)
		s.MemoryMiBSec += r.Counted.ActiveMs * int64(r.MemoryMiB) / 1000
	}
	out := []UsageItem{}
	for _, it := range sums {
		if q.After == nil || it.compare(*q.After) > 0 {
			out = append(out, *it)
		}
	}
	slices.SortFunc(out, UsageItem.compare)
	return withDisks(out, m.diskItems(q, q.now()), q.Limit), nil
}

func (m *Memory) UsageOfSandbox(ctx context.Context, id string) (SandboxUsed, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var u SandboxUsed
	for _, r := range m.data.UsageHours {
		if r.Sandbox == id {
			u.Used = u.Used.plus(r.Counted)
			if r.At.After(u.At) {
				u.At = r.At
			}
		}
	}
	return u, nil
}

// pruneUsage deletes the hours that ended before the given time. The caller
// holds m.mu.
func (m *Memory) pruneUsage(before, now time.Time) int64 {
	hour := usagePruneHour(before, now)
	n := len(m.data.UsageHours)
	m.data.UsageHours = slices.DeleteFunc(m.data.UsageHours, func(r usageRow) bool { return r.Hour < hour && r.At.Before(before) })
	gone := int64(n - len(m.data.UsageHours))
	if m.pruneDisks(hour) || gone > 0 {
		m.data.UsageKeptFrom = max(m.data.UsageKeptFrom, hour)
	}
	return gone
}

// usagePruneHour is the first hour to keep: one that isn't final yet stays,
// however short the retention is.
func usagePruneHour(before, now time.Time) int64 {
	return min(hourOf(before), hourOf(UsageFinalBefore(now)))
}

// ---- SQL ----

// usageSchema is migration 24.
func usageSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `
CREATE TABLE IF NOT EXISTS usage_hours (
    sandbox_id  TEXT NOT NULL,
    hour        INTEGER NOT NULL,
    source      TEXT NOT NULL,
    vcpus       INTEGER NOT NULL,
    memory_mib  INTEGER NOT NULL,
    owner_id    TEXT NOT NULL,
    said_ms     BIGINT NOT NULL,
    said_in     BIGINT NOT NULL,
    said_out    BIGINT NOT NULL,
    active_ms   BIGINT NOT NULL,
    bytes_in    BIGINT NOT NULL,
    bytes_out   BIGINT NOT NULL,
    at          ` + at + ` NOT NULL,
    PRIMARY KEY (sandbox_id, hour, source, vcpus, memory_mib)
);
CREATE INDEX IF NOT EXISTS usage_hours_hour ON usage_hours (hour);
CREATE INDEX IF NOT EXISTS usage_hours_owner ON usage_hours (owner_id, hour)
`
}

const usageColumns = "sandbox_id, hour, source, vcpus, memory_mib, owner_id, said_ms, said_in, said_out, active_ms, bytes_in, bytes_out, at, own_node"

func (s *SQL) usageArgs(r usageRow) []any {
	return []any{r.Sandbox, r.Hour, r.Source, r.VCPUs, r.MemoryMiB, r.Owner, r.Said.ActiveMs, r.Said.BytesIn, r.Said.BytesOut,
		r.Counted.ActiveMs, r.Counted.BytesIn, r.Counted.BytesOut, s.timeArg(r.At), s.boolArg(r.OwnNode)}
}

// usageStep is how many rows one statement writes.
const usageStep = 100

func (s *SQL) writeUsageTx(ctx context.Context, tx *sql.Tx, rows []usageRow) error {
	for part := range slices.Chunk(rows, usageStep) {
		var args []any
		for _, r := range part {
			args = append(args, s.usageArgs(r)...)
		}
		one := "(" + marks(len(args)/len(part)) + ")"
		q := "INSERT INTO usage_hours (" + usageColumns + ") VALUES " + strings.TrimSuffix(strings.Repeat(one+", ", len(part)), ", ") +
			` ON CONFLICT (sandbox_id, hour, source, vcpus, memory_mib) DO UPDATE SET said_ms = excluded.said_ms, said_in = excluded.said_in,
			said_out = excluded.said_out, active_ms = excluded.active_ms, bytes_in = excluded.bytes_in, bytes_out = excluded.bytes_out, at = excluded.at`
		if _, err := tx.ExecContext(ctx, s.rebind(q), args...); err != nil {
			return err
		}
	}
	return nil
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

func (s *SQL) AddUsage(ctx context.Context, from UsageSource, totals []UsageTotal, now time.Time) error {
	if len(totals) == 0 {
		return nil
	}
	var ids []any
	seen := map[string]bool{}
	for _, t := range totals {
		if !seen[t.SandboxID] {
			seen[t.SandboxID] = true
			ids = append(ids, t.SandboxID)
		}
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		// A report that a node sent again, to another replica, waits for the first.
		if err := s.txLock(ctx, tx, "usage/"+from.Name); err != nil {
			return err
		}
		owners := map[string]string{}
		rows, err := tx.QueryContext(ctx, s.rebind("SELECT id, owner_id, COALESCE(node_id, '') FROM sandboxes WHERE id IN ("+marks(len(ids))+")"), ids...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, owner, node string
			if err := rows.Scan(&id, &owner, &node); err != nil {
				return err
			}
			if from.OwnNode == "" || node == from.OwnNode {
				owners[id] = owner
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		args := append([]any{from.Name}, ids...)
		hours := usageHours(totals, now)
		for _, h := range hours {
			args = append(args, h)
		}
		rows, err = tx.QueryContext(ctx, s.rebind("SELECT "+usageColumns+" FROM usage_hours WHERE source = ? AND sandbox_id IN ("+marks(len(ids))+
			") AND hour IN ("+marks(len(hours))+")"), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		has := map[usageKey]usageRow{}
		for rows.Next() {
			var r usageRow
			var at, own any
			if err := rows.Scan(&r.Sandbox, &r.Hour, &r.Source, &r.VCPUs, &r.MemoryMiB, &r.Owner, &r.Said.ActiveMs, &r.Said.BytesIn, &r.Said.BytesOut,
				&r.Counted.ActiveMs, &r.Counted.BytesIn, &r.Counted.BytesOut, &at, &own); err != nil {
				return err
			}
			r.OwnNode = scanBool(own)
			has[r.key()] = r
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return s.writeUsageTx(ctx, tx, addUsage(has, from, totals, owners, now.UTC()))
	})
}

// ownersFirst is the period from which on SumUsage looks for the owners of the
// page before it adds up anything. A shorter one has few hours to go through,
// maybe fewer than there are owners.
const ownersFirst = 24 * time.Hour

// usersQuery is the owners from one on, in order, until enough of them (n) used
// something in a period. It goes from owner to owner in the index, not through
// their hours. Each that did has at least one item, so those of a page are
// within as many. (The recursion counts, because SQLite runs it to its end
// before it looks at a LIMIT outside.)
const usersQuery = `WITH RECURSIVE w(o, n) AS (SELECT MIN(owner_id), 0 FROM usage_hours WHERE owner_id >= ?
		UNION ALL SELECT (SELECT MIN(owner_id) FROM usage_hours WHERE owner_id > w.o),
			n + EXISTS (SELECT 1 FROM usage_hours u WHERE u.owner_id = w.o AND u.hour >= ? AND u.hour < ? AND (u.active_ms > 0 OR u.bytes_in > 0 OR u.bytes_out > 0))
		FROM w WHERE w.o IS NOT NULL AND n < ?)
	SELECT o FROM w`

func (s *SQL) sumQuery(q UsageQuery) (string, []any) {
	owner, sandbox := "owner_id", "sandbox_id"
	if s.pg {
		owner += ` COLLATE "C"` // the order of Go, and of SQLite
		sandbox += ` COLLATE "C"`
	}
	if !q.BySandbox {
		sandbox = "''"
	}
	start := "0"
	if per := int64(q.Per / time.Hour); per > 0 {
		start = fmt.Sprintf("hour / %d * %d", per, per)
	}
	where, args := "hour >= ? AND hour < ? AND (active_ms > 0 OR bytes_in > 0 OR bytes_out > 0)", []any{hourOf(q.From), hourOf(q.To)}
	if q.Owner != "" {
		where, args = where+" AND owner_id = ?", append(args, q.Owner)
	}
	if q.SandboxID != "" {
		where, args = where+" AND sandbox_id = ?", append(args, q.SandboxID)
	}
	if a := q.After; a != nil {
		at := int64(0)
		if !a.Start.IsZero() {
			at = hourOf(a.Start)
		}
		where, args = where+" AND ("+owner+", "+sandbox+", "+start+", own_node) > (?, ?, ?, ?)", append(args, a.OwnerID, a.SandboxID, at, s.boolArg(a.OwnNode))
	}
	if !s.pg && q.Owner == "" && q.SandboxID == "" && q.To.Sub(q.From) >= ownersFirst {
		after := ""
		if q.After != nil {
			after = q.After.OwnerID
		}
		// One more: the owner of the cursor may have nothing left.
		where, args = where+" AND owner_id IN ("+usersQuery+")", append(args, after, hourOf(q.From), hourOf(q.To), q.Limit+1)
	}
	return `SELECT o, sb, st, own_node, CAST(SUM(active_ms) AS BIGINT), CAST(SUM(bytes_in) AS BIGINT), CAST(SUM(bytes_out) AS BIGINT),
		CAST(SUM(active_ms * vcpus) AS BIGINT), CAST(SUM(active_ms * memory_mib / 1000) AS BIGINT)
		FROM (SELECT ` + owner + " AS o, " + sandbox + " AS sb, " + start + ` AS st, active_ms, bytes_in, bytes_out, vcpus, memory_mib, own_node FROM usage_hours WHERE ` + where + `) t
		GROUP BY o, sb, st, own_node ORDER BY o, sb, st, own_node LIMIT ?`, append(args, q.Limit)
}

func (s *SQL) SumUsage(ctx context.Context, q UsageQuery) ([]UsageItem, error) {
	sum, args := s.sumQuery(q)
	rows, err := s.query(ctx, sum, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageItem{}
	for rows.Next() {
		var it UsageItem
		var at int64
		var own any
		if err := rows.Scan(&it.OwnerID, &it.SandboxID, &at, &own, &it.ActiveMs, &it.BytesIn, &it.BytesOut, &it.VCPUMs, &it.MemoryMiBSec); err != nil {
			return nil, err
		}
		it.OwnNode = scanBool(own)
		if q.Per > 0 {
			it.Start = hourTime(at)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	disks, err := s.diskItems(ctx, q, q.now())
	if err != nil {
		return nil, err
	}
	// After the rows: PruneHistory writes this before it deletes any.
	from, err := s.usageKeptFrom(ctx)
	if err != nil {
		return nil, err
	}
	if hourOf(q.From) < from {
		return nil, &UsagePrunedError{hourTime(from)}
	}
	return withDisks(out, disks, q.Limit), nil
}

func (s *SQL) usageKeptFrom(ctx context.Context) (int64, error) {
	v, err := s.GetSetting(ctx, usageKeptFrom)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

func (s *SQL) UsageOfSandbox(ctx context.Context, id string) (u SandboxUsed, err error) {
	var at any
	err = s.queryRow(ctx, `SELECT CAST(COALESCE(SUM(active_ms), 0) AS BIGINT), CAST(COALESCE(SUM(bytes_in), 0) AS BIGINT), CAST(COALESCE(SUM(bytes_out), 0) AS BIGINT), MAX(at)
		FROM usage_hours WHERE sandbox_id = ?`, id).Scan(&u.ActiveMs, &u.BytesIn, &u.BytesOut, &at)
	if err != nil || at == nil {
		return u, err
	}
	u.At = scanTime(at)
	return u, nil
}

// pruneUsage deletes the hours that ended before the given time.
func (s *SQL) pruneUsage(ctx context.Context, before, now time.Time) (int64, error) {
	hour := usagePruneHour(before, now)
	const old = "FROM usage_hours WHERE hour < ? AND at < ?"
	var any int
	err := s.queryRow(ctx, "SELECT 1 "+old+" UNION ALL SELECT 1 FROM disk_spans WHERE "+oldSpans+" LIMIT 1", hour, s.timeArg(before), hour*3600e3).Scan(&any)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if from, err := s.usageKeptFrom(ctx); err != nil {
		return 0, err
	} else if from < hour {
		if err := s.SetSetting(ctx, usageKeptFrom, strconv.FormatInt(hour, 10)); err != nil {
			return 0, err
		}
	}
	if err := s.pruneDisks(ctx, hour); err != nil {
		return 0, err
	}
	var gone int64
	for { // an hour at a time
		start := time.Now()
		var oldest sql.NullInt64
		if err := s.queryRow(ctx, "SELECT MIN(hour) "+old, hour, s.timeArg(before)).Scan(&oldest); err != nil || !oldest.Valid {
			return gone, err
		}
		n, err := s.pruned(ctx, "DELETE FROM usage_hours WHERE hour = ? AND at < ?", oldest.Int64, s.timeArg(before))
		gone += n
		if err != nil {
			return gone, err
		}
		if err := yield(ctx, time.Since(start)); err != nil {
			return gone, err
		}
	}
}

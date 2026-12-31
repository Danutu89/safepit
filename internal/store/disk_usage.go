package store

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"
)

// The disk of a sandbox counts from its create to its delete, whether it runs
// or not, so nobody has to measure it: disk_spans has from when to when each
// sandbox had a disk of which size, and SumUsage works out the rest. What has
// passed doesn't change, because a span only begins and ends now.
//
// In a database triggers on the sandboxes write the spans. That is one place for
// everything that makes, resizes, loses and deletes one, also for a server of an
// older version beside this one: a delete that it forgot to tell would count for
// ever.

// diskSpan is a time for which a sandbox had a disk of one size.
type diskSpan struct {
	Owner   string `json:"owner_id"`
	Sandbox string `json:"sandbox_id"`
	DiskMiB int    `json:"disk_mib"`
	Began   int64  `json:"began"` // in ms since 1970
	Ended   *int64 `json:"ended,omitempty"`
	OwnNode bool   `json:"own_node,omitempty"` // it was on a node of its owner
}

// hasDisk reports whether the disk of s counts. In the triggers it is diskCounts.
func (s Sandbox) hasDisk() bool {
	return s.DeletedAt == nil && s.State != "lost" && s.State != "error" && s.State != "destroyed" && s.DiskMiB > 0
}

// mibSec adds up MiB times milliseconds: in ms alone it would be too much for an
// owner with many disks.
type mibSec struct{ whole, rest int64 }

func (m *mibSec) add(mib int, ms int64) {
	n := int64(mib)*ms + m.rest
	m.whole, m.rest = m.whole+n/1000, n%1000
}

// diskItems is q for the disks alone. next gives spans in the order of owner,
// sandbox and begin.
func diskItems(q UsageQuery, now time.Time, next func() (diskSpan, bool, error)) ([]UsageItem, error) {
	from, to := q.From.UnixMilli(), min(q.To.UnixMilli(), now.UnixMilli())
	per := q.Per.Milliseconds()
	out := []UsageItem{}
	var of UsageItem // the one that sums is about
	type part struct {
		at  int64
		own bool
	}
	sums := map[part]*mibSec{}
	flush := func() {
		for _, p := range slices.SortedFunc(maps.Keys(sums), func(a, b part) int { return cmp.Or(cmp.Compare(a.at, b.at), falseFirst(a.own, b.own)) }) {
			it := of
			it.OwnNode = p.own
			if per > 0 {
				it.Start = time.UnixMilli(p.at).UTC()
			}
			if it.DiskMiBSec = sums[p].whole; it.DiskMiBSec > 0 && (q.After == nil || it.compare(*q.After) > 0) && len(out) < q.Limit {
				out = append(out, it)
			}
		}
		clear(sums)
	}
	for {
		s, ok, err := next()
		if err != nil {
			return nil, err
		}
		it := UsageItem{OwnerID: s.Owner}
		if q.BySandbox {
			it.SandboxID = s.Sandbox
		}
		if !ok || it != of {
			if flush(); !ok || len(out) == q.Limit {
				return out, nil
			}
			of = it
		}
		end := to
		if s.Ended != nil {
			end = min(end, *s.Ended)
		}
		for at := max(from, s.Began); at < end; {
			start, stop := from, end
			if per > 0 {
				start = at / per * per
				stop = min(end, start+per)
			}
			p := part{start, s.OwnNode}
			if sums[p] == nil {
				sums[p] = &mibSec{}
			}
			sums[p].add(s.DiskMiB, stop-at)
			at = stop
		}
	}
}

func (it UsageItem) compare(o UsageItem) int {
	return cmp.Or(cmp.Compare(it.OwnerID, o.OwnerID), cmp.Compare(it.SandboxID, o.SandboxID), it.Start.Compare(o.Start), falseFirst(it.OwnNode, o.OwnNode))
}

func falseFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// withDisks is the first items of ran and disks together. Each has the first of
// its own, in order.
func withDisks(ran, disks []UsageItem, limit int) []UsageItem {
	out := make([]UsageItem, 0, min(len(ran)+len(disks), limit))
	for len(out) < limit && len(ran)+len(disks) > 0 {
		var c int
		switch {
		case len(ran) == 0:
			c = 1
		case len(disks) == 0:
			c = -1
		default:
			c = ran[0].compare(disks[0])
		}
		var it UsageItem
		if c <= 0 {
			it, ran = ran[0], ran[1:]
		} else {
			it = disks[0]
		}
		if c >= 0 {
			it.DiskMiBSec, disks = disks[0].DiskMiBSec, disks[1:]
		}
		out = append(out, it)
	}
	return out
}

// ---- memory ----

// noteDisk has the spans say what the sandbox is now. The caller holds m.mu.
func (m *Memory) noteDisk(id string, now time.Time) {
	s, ok := m.data.Sandboxes[id]
	spans, at := m.data.DiskSpans[id], now.UnixMilli()
	if !ok { // it waits for a place again
		if n := len(spans); n > 0 && spans[n-1].Ended == nil {
			m.setSpans(id, spans[:n-1])
		}
		return
	}
	if n := len(spans); n > 0 && spans[n-1].Ended == nil {
		last := spans[n-1]
		if s.hasDisk() && last.DiskMiB == s.DiskMiB && last.Owner == s.OwnerID {
			return
		}
		at = max(at, last.Began)
		last.Ended = &at
		spans = append(slices.Clone(spans[:n-1]), last)
	}
	if s.hasDisk() {
		spans = append(slices.Clone(spans), diskSpan{Owner: s.OwnerID, Sandbox: id, DiskMiB: s.DiskMiB, Began: at, OwnNode: m.data.Nodes[s.NodeID].OwnerID != ""})
	}
	m.setSpans(id, spans)
}

func (m *Memory) setSpans(id string, spans []diskSpan) {
	if len(spans) == 0 {
		delete(m.data.DiskSpans, id)
		return
	}
	if m.data.DiskSpans == nil {
		m.data.DiskSpans = map[string][]diskSpan{}
	}
	m.data.DiskSpans[id] = spans
}

// diskItems is for SumUsage. The caller holds m.mu.
func (m *Memory) diskItems(q UsageQuery, now time.Time) []UsageItem {
	var spans []diskSpan
	for id, l := range m.data.DiskSpans {
		if q.SandboxID != "" && id != q.SandboxID {
			continue
		}
		for _, s := range l {
			if q.Owner == "" || s.Owner == q.Owner {
				spans = append(spans, s)
			}
		}
	}
	slices.SortStableFunc(spans, func(a, b diskSpan) int {
		return cmp.Or(cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.Sandbox, b.Sandbox), cmp.Compare(a.Began, b.Began))
	})
	out, _ := diskItems(q, now, func() (s diskSpan, ok bool, err error) {
		if ok = len(spans) > 0; ok {
			s, spans = spans[0], spans[1:]
		}
		return s, ok, nil
	})
	return out
}

// pruneDisks forgets the spans that ended before the hour, and reports whether
// there were any. The caller holds m.mu.
func (m *Memory) pruneDisks(hour int64) (any bool) {
	for id, spans := range m.data.DiskSpans {
		left := slices.DeleteFunc(slices.Clone(spans), func(s diskSpan) bool { return s.Ended != nil && *s.Ended < hour*3600e3 })
		if len(left) < len(spans) {
			any = true
			m.setSpans(id, left)
		}
	}
	return any
}

// ---- SQL ----

// diskCounts is hasDisk of the row r of a trigger.
func diskCounts(r string) string {
	return "(" + r + ".deleted_at IS NULL AND " + r + ".state NOT IN ('lost', 'error', 'destroyed') AND " + r + ".disk_mib > 0)"
}

// diskSchema is migration 36. It counts what there is from now on.
func diskSchema(pg bool) string {
	text, now := "TEXT", "CAST(strftime('%s', 'now') AS INTEGER) * 1000"
	if pg {
		text, now = `TEXT COLLATE "C"`, "CAST(EXTRACT(EPOCH FROM now()) * 1000 AS BIGINT)" // the order of Go
	}
	return `
CREATE TABLE IF NOT EXISTS disk_spans (
    owner_id    ` + text + ` NOT NULL,
    sandbox_id  ` + text + ` NOT NULL,
    began       BIGINT NOT NULL,
    ended       BIGINT,
    disk_mib    INTEGER NOT NULL,
    PRIMARY KEY (owner_id, sandbox_id, began)
);
CREATE UNIQUE INDEX IF NOT EXISTS disk_spans_open ON disk_spans (sandbox_id) WHERE ended IS NULL;
CREATE INDEX IF NOT EXISTS disk_spans_ended ON disk_spans (ended) WHERE ended IS NOT NULL;
` + openSpans(now, false)
}

// ofOwnNode is whether the node of the row r of sandboxes belongs to an owner.
func ofOwnNode(r string) string {
	return "EXISTS (SELECT 1 FROM nodes n WHERE n.id = " + r + ".node_id AND n.owner_id <> '')"
}

// openSpans begins a span for each sandbox that has none. Without own the
// database is from before migration 37.
func openSpans(now string, own bool) string {
	col, val := "", ""
	if own {
		col, val = ", own_node", ", "+ofOwnNode("s")
	}
	return "INSERT INTO disk_spans (owner_id, sandbox_id, began, disk_mib" + col + ") SELECT s.owner_id, s.id, " + now + ", s.disk_mib" + val + " FROM sandboxes s WHERE " +
		diskCounts("s") + " ON CONFLICT DO NOTHING"
}

// diskTriggers go with diskSchema, and with own with migration 37. Each is one
// statement with others in it.
func diskTriggers(pg, own bool) []string {
	changed := "(" + diskCounts("OLD") + " <> " + diskCounts("NEW") + " OR OLD.disk_mib <> NEW.disk_mib OR OLD.owner_id <> NEW.owner_id)"
	drop := "DELETE FROM disk_spans WHERE sandbox_id = OLD.id AND ended IS NULL"
	col, val := "", ""
	if own {
		col, val = ", own_node", ", "+ofOwnNode("NEW")
	}
	// A second one in the same millisecond takes the place of the first.
	add := func(at string) string {
		return "INSERT INTO disk_spans (owner_id, sandbox_id, began, disk_mib" + col + ") SELECT NEW.owner_id, NEW.id, " + at + ", NEW.disk_mib" + val + " WHERE " + diskCounts("NEW") +
			" ON CONFLICT (owner_id, sandbox_id, began) DO UPDATE SET disk_mib = excluded.disk_mib, ended = NULL"
	}
	if !pg {
		const at = "NEW.updated_at / 1000000"
		return []string{
			"CREATE TRIGGER IF NOT EXISTS disk_spans_insert AFTER INSERT ON sandboxes WHEN " + diskCounts("NEW") + " BEGIN " + add(at) + "; END",
			"CREATE TRIGGER IF NOT EXISTS disk_spans_update AFTER UPDATE OF state, disk_mib, deleted_at, owner_id ON sandboxes WHEN " + changed +
				" BEGIN UPDATE disk_spans SET ended = MAX(began, " + at + ") WHERE sandbox_id = NEW.id AND ended IS NULL; " + add(at) + "; END",
			"CREATE TRIGGER IF NOT EXISTS disk_spans_delete AFTER DELETE ON sandboxes BEGIN " + drop + "; END",
		}
	}
	const at = "CAST(EXTRACT(EPOCH FROM NEW.updated_at) * 1000 AS BIGINT)"
	return []string{
		`CREATE OR REPLACE FUNCTION safepit_disk_spans() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'DELETE' THEN
		` + drop + `;
		RETURN NULL;
	END IF;
	IF TG_OP = 'UPDATE' THEN
		UPDATE disk_spans SET ended = GREATEST(began, ` + at + `) WHERE sandbox_id = NEW.id AND ended IS NULL;
	END IF;
	` + add(at) + `;
	RETURN NULL;
END $$`,
		"DROP TRIGGER IF EXISTS disk_spans_insert ON sandboxes",
		"DROP TRIGGER IF EXISTS disk_spans_update ON sandboxes",
		"DROP TRIGGER IF EXISTS disk_spans_delete ON sandboxes",
		"CREATE TRIGGER disk_spans_insert AFTER INSERT ON sandboxes FOR EACH ROW WHEN (" + diskCounts("NEW") + ") EXECUTE FUNCTION safepit_disk_spans()",
		"CREATE TRIGGER disk_spans_update AFTER UPDATE ON sandboxes FOR EACH ROW WHEN (" + changed + ") EXECUTE FUNCTION safepit_disk_spans()",
		"CREATE TRIGGER disk_spans_delete AFTER DELETE ON sandboxes FOR EACH ROW EXECUTE FUNCTION safepit_disk_spans()",
	}
}

// diskQuery is the spans of the period, from the cursor on.
func diskQuery(q UsageQuery) (string, []any) {
	where, args := "began < ? AND (ended IS NULL OR ended > ?)", []any{q.To.UnixMilli(), q.From.UnixMilli()}
	if q.Owner != "" {
		where, args = where+" AND owner_id = ?", append(args, q.Owner)
	}
	if q.SandboxID != "" {
		where, args = where+" AND sandbox_id = ?", append(args, q.SandboxID)
	}
	if a := q.After; a != nil && q.BySandbox {
		where, args = where+" AND (owner_id, sandbox_id) >= (?, ?)", append(args, a.OwnerID, a.SandboxID)
	} else if a != nil {
		where, args = where+" AND owner_id >= ?", append(args, a.OwnerID)
	}
	return "SELECT owner_id, sandbox_id, disk_mib, began, ended, own_node FROM disk_spans WHERE " + where + " ORDER BY owner_id, sandbox_id, began", args
}

func (s *SQL) diskItems(ctx context.Context, q UsageQuery, now time.Time) ([]UsageItem, error) {
	ask, args := diskQuery(q)
	rows, err := s.query(ctx, ask, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return diskItems(q, now, func() (d diskSpan, ok bool, err error) {
		if !rows.Next() {
			return d, false, rows.Err()
		}
		var ended sql.NullInt64
		var own any
		err = rows.Scan(&d.Owner, &d.Sandbox, &d.DiskMiB, &d.Began, &ended, &own)
		d.OwnNode = scanBool(own)
		if ended.Valid {
			d.Ended = &ended.Int64
		}
		return d, true, err
	})
}

// importDisksTx writes the spans of a JSON state in the place of those that the
// triggers made for its sandboxes.
func (s *SQL) importDisksTx(ctx context.Context, tx *sql.Tx, spans map[string][]diskSpan) error {
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, s.rebind(q), args...)
		return err
	}
	if err := exec("DELETE FROM disk_spans"); err != nil {
		return err
	}
	for _, l := range spans {
		for _, d := range l {
			if err := exec("INSERT INTO disk_spans (owner_id, sandbox_id, began, ended, disk_mib, own_node) VALUES (?, ?, ?, ?, ?, ?)", d.Owner, d.Sandbox, d.Began, d.Ended, d.DiskMiB, s.boolArg(d.OwnNode)); err != nil {
				return err
			}
		}
	}
	return exec(openSpans("CAST(? AS BIGINT)", true), time.Now().UnixMilli())
}

const oldSpans = "ended IS NOT NULL AND ended < ?"

// pruneDisks deletes the spans that ended before the hour, a day at a time.
func (s *SQL) pruneDisks(ctx context.Context, hour int64) error {
	before := hour * 3600e3
	for {
		start := time.Now()
		var oldest sql.NullInt64
		if err := s.queryRow(ctx, "SELECT MIN(ended) FROM disk_spans WHERE "+oldSpans, before).Scan(&oldest); err != nil || !oldest.Valid {
			return err
		}
		if _, err := s.pruned(ctx, "DELETE FROM disk_spans WHERE "+oldSpans, min(before, oldest.Int64+24*3600e3)); err != nil {
			return err
		}
		if err := yield(ctx, time.Since(start)); err != nil {
			return err
		}
	}
}

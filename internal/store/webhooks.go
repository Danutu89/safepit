package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// Webhook is where an owner wants to be told what happens to sandboxes.
type Webhook struct {
	ID      string `json:"id"`
	OwnerID string `json:"owner_id"`
	// KeyID is the restricted API key that made it, and gets only the events
	// of the sandboxes of that key. "" = all of the owner's.
	KeyID string `json:"key_id,omitempty"`
	URL   string `json:"url"`
	// Events are the types it wants, separated by commas; "" = all.
	Events      string `json:"events,omitempty"`
	Description string `json:"description,omitempty"`
	// Secret signs what is sent. PrevSecret, the one before the last rotation,
	// does too until PrevUntil. Both are encrypted by who calls the store.
	Secret     string     `json:"secret"`
	PrevSecret string     `json:"prev_secret,omitempty"`
	PrevUntil  *time.Time `json:"prev_until,omitempty"`
	Disabled   bool       `json:"disabled,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// States of a delivery.
const (
	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
)

// Delivery is one event on its way to one webhook.
type Delivery struct {
	// Seq is given by the store and grows: those with the same OrderKey go out
	// one after the other, in its order.
	Seq       int64  `json:"seq"`
	ID        string `json:"id"`
	WebhookID string `json:"webhook_id"`
	EventID   string `json:"event_id"`
	EventType string `json:"event_type"`
	SandboxID string `json:"sandbox_id,omitempty"`
	OrderKey  string `json:"order_key"`
	Payload   string `json:"payload"`

	State string `json:"state"`
	// Attempts counts those that began since it was made or retried by hand.
	Attempts int `json:"attempts"`
	// NextAttempt is when a pending one is due. While an attempt runs it is
	// when somebody else may take over from a process that died.
	NextAttempt time.Time  `json:"next_attempt"`
	Status      int        `json:"status,omitempty"` // HTTP status of the last answer
	Error       string     `json:"error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	DoneAt      *time.Time `json:"done_at,omitempty"`

	OwnerID string `json:"-"` // of the webhook, only from DueDeliveries
}

// DueSkip is what DueDeliveries leaves out: the webhooks of these owners, and
// these webhooks.
type DueSkip struct{ Owners, Webhooks []string }

// WebhookStore keeps webhooks and what is on its way to them.
type WebhookStore interface {
	// CreateWebhook returns ErrQuotaExceeded when the owner has max already.
	CreateWebhook(ctx context.Context, w Webhook, max int) error
	GetWebhook(ctx context.Context, id string) (Webhook, error)
	// ListWebhooks returns those of an owner ("" = of all), the oldest first.
	ListWebhooks(ctx context.Context, ownerID string) ([]Webhook, error)
	// UpdateWebhook writes the URL, Events, Description and Disabled of w.
	UpdateWebhook(ctx context.Context, w Webhook) error
	// RotateWebhook gives a webhook a new secret; the one it had stays good
	// until prevUntil.
	RotateWebhook(ctx context.Context, id, secret string, prevUntil, at time.Time) error
	// DeleteWebhook deletes a webhook and its deliveries.
	DeleteWebhook(ctx context.Context, id string) error

	// AddDeliveries adds pending deliveries, in their order. One whose webhook
	// is gone, or got the same event already, is left out.
	AddDeliveries(ctx context.Context, ds []Delivery) error
	// DueDeliveries returns up to limit pending deliveries that are due, the
	// longest due first: only the first pending one of each webhook and
	// OrderKey, and none of a disabled webhook or one in skip.
	DueDeliveries(ctx context.Context, now time.Time, limit int, skip DueSkip) ([]Delivery, error)
	// ClaimDelivery begins the next attempt of d, as it was read, and reports
	// false if somebody else did. Until then nobody else can claim it.
	ClaimDelivery(ctx context.Context, d Delivery, until time.Time) (bool, error)
	// FinishDelivery writes the State, NextAttempt, Status, Error and DoneAt of
	// d after its attempt number d.Attempts, unless a later one began.
	FinishDelivery(ctx context.Context, d Delivery) error
	GetDelivery(ctx context.Context, webhookID, id string) (Delivery, error)
	// ListDeliveries returns up to limit deliveries of a webhook, the newest
	// first, from before the one with the Seq before (0 = from the newest).
	ListDeliveries(ctx context.Context, webhookID string, before int64, limit int) ([]Delivery, error)
	// RetryDelivery makes a finished delivery pending again, as if new.
	// ErrConflict: it is pending already.
	RetryDelivery(ctx context.Context, webhookID, id string, at time.Time) error
	// PruneDeliveries deletes the deliveries made before a time.
	PruneDeliveries(ctx context.Context, before time.Time) (int64, error)
}

// ---- memory ----

func (m *Memory) hook(id string) *Webhook {
	for i := range m.data.Webhooks {
		if m.data.Webhooks[i].ID == id {
			return &m.data.Webhooks[i]
		}
	}
	return nil
}

func (m *Memory) CreateWebhook(ctx context.Context, w Webhook, limit int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, o := range m.data.Webhooks {
		if o.ID == w.ID {
			return ErrConflict
		}
		if o.OwnerID == w.OwnerID {
			n++
		}
	}
	if n >= limit {
		return ErrQuotaExceeded
	}
	m.data.Webhooks = append(m.data.Webhooks, w)
	return m.persist()
}

func (m *Memory) GetWebhook(ctx context.Context, id string) (Webhook, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if w := m.hook(id); w != nil {
		return *w, nil
	}
	return Webhook{}, ErrNotFound
}

func (m *Memory) ListWebhooks(ctx context.Context, ownerID string) ([]Webhook, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Webhook{}
	for _, w := range m.data.Webhooks {
		if ownerID == "" || w.OwnerID == ownerID {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b Webhook) int { return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

func (m *Memory) UpdateWebhook(ctx context.Context, w Webhook) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hook(w.ID)
	if h == nil {
		return ErrNotFound
	}
	h.URL, h.Events, h.Description, h.Disabled, h.UpdatedAt = w.URL, w.Events, w.Description, w.Disabled, w.UpdatedAt
	return m.persist()
}

func (m *Memory) RotateWebhook(ctx context.Context, id, secret string, prevUntil, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hook(id)
	if h == nil {
		return ErrNotFound
	}
	h.PrevSecret, h.PrevUntil, h.Secret, h.UpdatedAt = h.Secret, &prevUntil, secret, at
	return m.persist()
}

func (m *Memory) DeleteWebhook(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hook(id) == nil {
		return ErrNotFound
	}
	m.data.Webhooks = slices.DeleteFunc(m.data.Webhooks, func(w Webhook) bool { return w.ID == id })
	m.data.Deliveries = slices.DeleteFunc(m.data.Deliveries, func(d Delivery) bool { return d.WebhookID == id })
	return m.persist()
}

func (m *Memory) AddDeliveries(ctx context.Context, ds []Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	added := false
	for _, d := range ds {
		if m.hook(d.WebhookID) == nil || slices.ContainsFunc(m.data.Deliveries, func(o Delivery) bool {
			return o.WebhookID == d.WebhookID && o.EventID == d.EventID
		}) {
			continue
		}
		m.data.DeliverySeq++
		d.Seq, d.State = m.data.DeliverySeq, DeliveryPending
		m.data.Deliveries = append(m.data.Deliveries, d)
		added = true
	}
	if !added {
		return nil
	}
	return m.persist()
}

func (m *Memory) DueDeliveries(ctx context.Context, now time.Time, limit int, skip DueSkip) ([]Delivery, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out, seen := []Delivery{}, map[[2]string]bool{}
	for _, d := range m.data.Deliveries { // by Seq
		k := [2]string{d.WebhookID, d.OrderKey}
		if d.State != DeliveryPending || seen[k] {
			continue
		}
		seen[k] = true
		if h := m.hook(d.WebhookID); !d.NextAttempt.After(now) && h != nil && !h.Disabled &&
			!slices.Contains(skip.Owners, h.OwnerID) && !slices.Contains(skip.Webhooks, h.ID) {
			d.OwnerID = h.OwnerID
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Delivery) int {
		return cmp.Or(a.NextAttempt.Compare(b.NextAttempt), cmp.Compare(a.Seq, b.Seq))
	})
	return out[:min(limit, len(out))], nil
}

func (m *Memory) delivery(webhookID, id string) *Delivery {
	for i := range m.data.Deliveries {
		if d := &m.data.Deliveries[i]; d.ID == id && d.WebhookID == webhookID {
			return d
		}
	}
	return nil
}

func (m *Memory) ClaimDelivery(ctx context.Context, d Delivery, until time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.delivery(d.WebhookID, d.ID)
	if cur == nil || cur.State != DeliveryPending || cur.Attempts != d.Attempts || !cur.NextAttempt.Equal(d.NextAttempt) {
		return false, nil
	}
	cur.Attempts++
	cur.NextAttempt = until
	return true, m.persist()
}

func (m *Memory) FinishDelivery(ctx context.Context, d Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.delivery(d.WebhookID, d.ID)
	if cur == nil || cur.State != DeliveryPending || cur.Attempts != d.Attempts {
		return nil
	}
	cur.State, cur.NextAttempt, cur.Status, cur.Error, cur.DoneAt = d.State, d.NextAttempt, d.Status, d.Error, d.DoneAt
	return m.persist()
}

func (m *Memory) GetDelivery(ctx context.Context, webhookID, id string) (Delivery, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if d := m.delivery(webhookID, id); d != nil {
		return *d, nil
	}
	return Delivery{}, ErrNotFound
}

func (m *Memory) ListDeliveries(ctx context.Context, webhookID string, before int64, limit int) ([]Delivery, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Delivery{}
	for _, d := range slices.Backward(m.data.Deliveries) {
		if len(out) < limit && d.WebhookID == webhookID && (before == 0 || d.Seq < before) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *Memory) RetryDelivery(ctx context.Context, webhookID, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.delivery(webhookID, id)
	switch {
	case d == nil:
		return ErrNotFound
	case d.State == DeliveryPending:
		return ErrConflict
	}
	d.State, d.Attempts, d.NextAttempt, d.DoneAt = DeliveryPending, 0, at, nil
	return m.persist()
}

func (m *Memory) PruneDeliveries(ctx context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.data.Deliveries)
	m.data.Deliveries = slices.DeleteFunc(m.data.Deliveries, func(d Delivery) bool { return d.CreatedAt.Before(before) })
	if n -= len(m.data.Deliveries); n == 0 {
		return 0, nil
	}
	return int64(n), m.persist()
}

// ---- SQL ----

// webhooksSchema is migration 17.
func webhooksSchema(pg bool) string {
	at, no, seq := "INTEGER", "INTEGER NOT NULL DEFAULT 0", "INTEGER PRIMARY KEY AUTOINCREMENT"
	if pg {
		at, no, seq = "TIMESTAMPTZ", "BOOLEAN NOT NULL DEFAULT false", "BIGSERIAL PRIMARY KEY"
	}
	return `
CREATE TABLE IF NOT EXISTS webhooks (
    id           TEXT PRIMARY KEY,
    owner_id     TEXT NOT NULL,
    key_id       TEXT NOT NULL DEFAULT '',
    url          TEXT NOT NULL,
    events       TEXT NOT NULL DEFAULT '',
    description  TEXT NOT NULL DEFAULT '',
    secret       TEXT NOT NULL,
    prev_secret  TEXT NOT NULL DEFAULT '',
    prev_until   ` + at + `,
    disabled     ` + no + `,
    created_at   ` + at + ` NOT NULL,
    updated_at   ` + at + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS webhooks_owner ON webhooks (owner_id);
CREATE TABLE IF NOT EXISTS webhook_deliveries (
    seq           ` + seq + `,
    id            TEXT NOT NULL UNIQUE,
    webhook_id    TEXT NOT NULL,
    event_id      TEXT NOT NULL,
    event_type    TEXT NOT NULL,
    sandbox_id    TEXT NOT NULL DEFAULT '',
    order_key     TEXT NOT NULL,
    payload       TEXT NOT NULL,
    state         TEXT NOT NULL,
    attempts      INTEGER NOT NULL DEFAULT 0,
    next_attempt  ` + at + ` NOT NULL,
    status        INTEGER NOT NULL DEFAULT 0,
    error         TEXT NOT NULL DEFAULT '',
    created_at    ` + at + ` NOT NULL,
    done_at       ` + at + `,
    UNIQUE (webhook_id, event_id)
);
CREATE INDEX IF NOT EXISTS webhook_deliveries_due ON webhook_deliveries (next_attempt) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS webhook_deliveries_order ON webhook_deliveries (webhook_id, order_key, seq) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS webhook_deliveries_list ON webhook_deliveries (webhook_id, seq);
CREATE INDEX IF NOT EXISTS webhook_deliveries_age ON webhook_deliveries (created_at);
`
}

const (
	webhookCols   = "id, owner_id, key_id, url, events, description, secret, prev_secret, prev_until, disabled, created_at, updated_at"
	insertWebhook = "INSERT INTO webhooks (" + webhookCols + ") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	deliveryCols  = "seq, id, webhook_id, event_id, event_type, sandbox_id, order_key, payload, state, attempts, next_attempt, status, error, created_at, done_at"
)

func (s *SQL) webhookArgs(w Webhook) []any {
	return []any{w.ID, w.OwnerID, w.KeyID, w.URL, w.Events, w.Description, w.Secret, w.PrevSecret, s.timePtr(w.PrevUntil),
		s.boolArg(w.Disabled), s.timeArg(w.CreatedAt), s.timeArg(w.UpdatedAt)}
}

func scanWebhook(sc interface{ Scan(...any) error }) (Webhook, error) {
	var w Webhook
	var until, disabled, created, updated any
	err := sc.Scan(&w.ID, &w.OwnerID, &w.KeyID, &w.URL, &w.Events, &w.Description, &w.Secret, &w.PrevSecret, &until, &disabled, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Webhook{}, ErrNotFound
	}
	w.PrevUntil, w.Disabled, w.CreatedAt, w.UpdatedAt = scanTimePtr(until), scanBool(disabled), scanTime(created), scanTime(updated)
	return w, err
}

func scanDelivery(sc interface{ Scan(...any) error }) (Delivery, error) {
	var d Delivery
	var next, created, done any
	err := sc.Scan(&d.Seq, &d.ID, &d.WebhookID, &d.EventID, &d.EventType, &d.SandboxID, &d.OrderKey, &d.Payload, &d.State, &d.Attempts, &next, &d.Status, &d.Error, &created, &done)
	if errors.Is(err, sql.ErrNoRows) {
		return Delivery{}, ErrNotFound
	}
	d.NextAttempt, d.CreatedAt, d.DoneAt = scanTime(next), scanTime(created), scanTimePtr(done)
	return d, err
}

func (s *SQL) CreateWebhook(ctx context.Context, w Webhook, limit int) error {
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, "webhooks/"+w.OwnerID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM webhooks WHERE owner_id = ?"), w.OwnerID).Scan(&n); err != nil {
			return err
		}
		if n >= limit {
			return ErrQuotaExceeded
		}
		_, err := tx.ExecContext(ctx, s.rebind(insertWebhook), s.webhookArgs(w)...)
		return err
	})
	if isUniqueErr(err) {
		return ErrConflict
	}
	return err
}

func (s *SQL) GetWebhook(ctx context.Context, id string) (Webhook, error) {
	return scanWebhook(s.queryRow(ctx, "SELECT "+webhookCols+" FROM webhooks WHERE id = ?", id))
}

func (s *SQL) ListWebhooks(ctx context.Context, ownerID string) ([]Webhook, error) {
	where, args := "", []any(nil)
	if ownerID != "" {
		where, args = " WHERE owner_id = ?", []any{ownerID}
	}
	return scanAll(scanWebhook)(s.query(ctx, "SELECT "+webhookCols+" FROM webhooks"+where+" ORDER BY created_at, id", args...))
}

// scanAll reads every row of a query with scan.
func scanAll[T any](scan func(interface{ Scan(...any) error }) (T, error)) func(*sql.Rows, error) ([]T, error) {
	return func(rows *sql.Rows, err error) ([]T, error) {
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []T{}
		for rows.Next() {
			v, err := scan(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, rows.Err()
	}
}

func (s *SQL) UpdateWebhook(ctx context.Context, w Webhook) error {
	return affected(s.exec(ctx, "UPDATE webhooks SET url = ?, events = ?, description = ?, disabled = ?, updated_at = ? WHERE id = ?",
		w.URL, w.Events, w.Description, s.boolArg(w.Disabled), s.timeArg(w.UpdatedAt), w.ID))
}

func (s *SQL) RotateWebhook(ctx context.Context, id, secret string, prevUntil, at time.Time) error {
	return affected(s.exec(ctx, "UPDATE webhooks SET prev_secret = secret, prev_until = ?, secret = ?, updated_at = ? WHERE id = ?",
		s.timeArg(prevUntil), secret, s.timeArg(at), id))
}

func (s *SQL) DeleteWebhook(ctx context.Context, id string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := affected(tx.ExecContext(ctx, s.rebind("DELETE FROM webhooks WHERE id = ?"), id)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.rebind("DELETE FROM webhook_deliveries WHERE webhook_id = ?"), id)
		return err
	})
}

func (s *SQL) AddDeliveries(ctx context.Context, ds []Delivery) error {
	if len(ds) == 0 {
		return nil
	}
	var hooks []any
	for _, d := range ds {
		if !slices.Contains(hooks, any(d.WebhookID)) {
			hooks = append(hooks, d.WebhookID)
		}
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		// The row locks keep a delete of a webhook from leaving these behind.
		q := "SELECT id FROM webhooks WHERE id IN (" + marks(len(hooks)) + ") ORDER BY id"
		if s.pg {
			q += " FOR KEY SHARE"
		}
		there, err := s.stringsTx(ctx, tx, q, hooks...)
		if err != nil {
			return err
		}
		ds := slices.DeleteFunc(slices.Clone(ds), func(d Delivery) bool { return !slices.Contains(there, d.WebhookID) })
		for part := range slices.Chunk(ds, 100) {
			var args []any
			for _, d := range part {
				args = append(args, d.ID, d.WebhookID, d.EventID, d.EventType, d.SandboxID, d.OrderKey, d.Payload, s.timeArg(d.NextAttempt), s.timeArg(d.CreatedAt))
			}
			rows := strings.TrimSuffix(strings.Repeat("(?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?), ", len(part)), ", ")
			// They get their seq in the order of the rows.
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO webhook_deliveries
				(id, webhook_id, event_id, event_type, sandbox_id, order_key, payload, state, next_attempt, created_at)
				VALUES `+rows+` ON CONFLICT (webhook_id, event_id) DO NOTHING`), args...); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQL) DueDeliveries(ctx context.Context, now time.Time, limit int, skip DueSkip) ([]Delivery, error) {
	q, args := s.dueQuery(now, limit, skip)
	return scanAll(func(sc interface{ Scan(...any) error }) (Delivery, error) {
		var owner string
		d, err := scanDelivery(scanMore{sc, &owner})
		d.OwnerID = owner
		return d, err
	})(s.query(ctx, q, args...))
}

func (s *SQL) dueQuery(now time.Time, limit int, skip DueSkip) (string, []any) {
	args := []any{s.timeArg(now)}
	// Both lists are compared before the look for an earlier delivery, which
	// costs more: what is left out may be most of the table.
	in := func(ids []string) string {
		for _, id := range ids {
			args = append(args, id)
		}
		return " IN (" + marks(len(ids)) + ")"
	}
	not := ""
	if len(skip.Webhooks) > 0 {
		not += " AND d.webhook_id NOT" + in(skip.Webhooks)
	}
	if len(skip.Owners) > 0 {
		not += " AND d.webhook_id NOT IN (SELECT id FROM webhooks WHERE owner_id" + in(skip.Owners) + ")"
	}
	q := "SELECT d." + strings.ReplaceAll(deliveryCols, ", ", ", d.") + `, (SELECT owner_id FROM webhooks WHERE id = d.webhook_id)
	FROM webhook_deliveries d
	WHERE d.state = 'pending' AND d.next_attempt <= ?` + not + `
	AND NOT EXISTS (SELECT 1 FROM webhook_deliveries e
		WHERE e.state = 'pending' AND e.webhook_id = d.webhook_id AND e.order_key = d.order_key AND e.seq < d.seq)
	AND EXISTS (SELECT 1 FROM webhooks w WHERE w.id = d.webhook_id AND w.disabled = ?)
	ORDER BY d.next_attempt, d.seq LIMIT ?`
	return q, append(args, s.boolArg(false), limit)
}

// scanMore scans one more column, the last.
type scanMore struct {
	row  interface{ Scan(...any) error }
	last any
}

func (s scanMore) Scan(dest ...any) error { return s.row.Scan(append(dest, s.last)...) }

func (s *SQL) ClaimDelivery(ctx context.Context, d Delivery, until time.Time) (bool, error) {
	err := affected(s.exec(ctx, "UPDATE webhook_deliveries SET attempts = attempts + 1, next_attempt = ? WHERE id = ? AND state = 'pending' AND attempts = ? AND next_attempt = ?",
		s.timeArg(until), d.ID, d.Attempts, s.timeArg(d.NextAttempt)))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *SQL) FinishDelivery(ctx context.Context, d Delivery) error {
	_, err := s.exec(ctx, "UPDATE webhook_deliveries SET state = ?, next_attempt = ?, status = ?, error = ?, done_at = ? WHERE id = ? AND state = 'pending' AND attempts = ?",
		d.State, s.timeArg(d.NextAttempt), d.Status, d.Error, s.timePtr(d.DoneAt), d.ID, d.Attempts)
	return err
}

func (s *SQL) GetDelivery(ctx context.Context, webhookID, id string) (Delivery, error) {
	return scanDelivery(s.queryRow(ctx, "SELECT "+deliveryCols+" FROM webhook_deliveries WHERE id = ? AND webhook_id = ?", id, webhookID))
}

func (s *SQL) ListDeliveries(ctx context.Context, webhookID string, before int64, limit int) ([]Delivery, error) {
	q, args := "SELECT "+deliveryCols+" FROM webhook_deliveries WHERE webhook_id = ?", []any{webhookID}
	if before != 0 {
		q, args = q+" AND seq < ?", append(args, before)
	}
	return scanAll(scanDelivery)(s.query(ctx, q+" ORDER BY seq DESC LIMIT ?", append(args, limit)...))
}

func (s *SQL) RetryDelivery(ctx context.Context, webhookID, id string, at time.Time) error {
	err := affected(s.exec(ctx, "UPDATE webhook_deliveries SET state = 'pending', attempts = 0, next_attempt = ?, done_at = NULL WHERE id = ? AND webhook_id = ? AND state <> 'pending'",
		s.timeArg(at), id, webhookID))
	if errors.Is(err, ErrNotFound) {
		if _, gerr := s.GetDelivery(ctx, webhookID, id); gerr == nil {
			return ErrConflict
		}
	}
	return err
}

func (s *SQL) PruneDeliveries(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	for {
		start := time.Now()
		n, err := s.pruned(ctx, "DELETE FROM webhook_deliveries WHERE seq IN (SELECT seq FROM webhook_deliveries WHERE created_at < ? ORDER BY created_at LIMIT ?)", s.timeArg(before), historyStep)
		total += n
		if err != nil || n < historyStep {
			return total, err
		}
		if err := yield(ctx, time.Since(start)); err != nil {
			return total, err
		}
	}
}

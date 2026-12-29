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
)

// AccessRequest is a sandbox's wish to reach more hosts, until a human decides
// it. Hosts are in the canonical spelling and order the gateway gives them, so
// that equal lists mean the same hosts.
type AccessRequest struct {
	ID        string     `json:"id"`
	OwnerID   string     `json:"owner_id"`
	SandboxID string     `json:"sandbox_id"`
	Hosts     []string   `json:"hosts"`
	Reason    string     `json:"reason,omitempty"`
	State     string     `json:"state"` // pending | approved | denied
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// AccessRequestQuery selects the requests of an owner; SandboxID and State
// narrow it when they are set.
type AccessRequestQuery struct {
	OwnerID   string
	SandboxID string
	State     string
}

// ErrTooManyAccessRequests is returned by CreateAccessRequest when the sandbox
// has its limit of pending requests.
var ErrTooManyAccessRequests = errors.New("store: too many pending access requests")

// AccessRequestStore keeps access requests. They go with their sandbox:
// DeleteSandbox drops them.
type AccessRequestStore interface {
	// CreateAccessRequest adds ar, pending, to a live sandbox of ar.OwnerID.
	// When a pending request of that sandbox has the same Hosts it returns that
	// one instead, and made is false. ErrTooManyAccessRequests: the sandbox has
	// limit pending (0 = no limit); ErrNotFound: no such live sandbox of the
	// owner. evs are written when it is made.
	CreateAccessRequest(ctx context.Context, ar AccessRequest, limit int, evs ...Event) (got AccessRequest, made bool, err error)
	GetAccessRequest(ctx context.Context, id string) (AccessRequest, error)
	// ListAccessRequests returns what q selects, the oldest first.
	ListAccessRequests(ctx context.Context, q AccessRequestQuery) ([]AccessRequest, error)
	// DecideAccessRequest moves a pending request to state, as of at.
	// ErrConflict: it is not pending any more; ErrNotFound: there is none.
	DecideAccessRequest(ctx context.Context, id, state string, at time.Time, evs ...Event) error
}

const accessPending = "pending"

func sortAccessRequests(l []AccessRequest) {
	slices.SortFunc(l, func(a, b AccessRequest) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
}

func cloneAccessRequest(ar AccessRequest) AccessRequest {
	ar.Hosts = slices.Clone(ar.Hosts)
	if ar.DecidedAt != nil {
		t := *ar.DecidedAt
		ar.DecidedAt = &t
	}
	return ar
}

// ---- memory ----

func (m *Memory) CreateAccessRequest(ctx context.Context, ar AccessRequest, limit int, evs ...Event) (AccessRequest, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sb, ok := m.data.Sandboxes[ar.SandboxID]; !ok || sb.DeletedAt != nil || sb.OwnerID != ar.OwnerID {
		return AccessRequest{}, false, ErrNotFound
	}
	pending := 0
	for _, o := range m.data.AccessRequests {
		if o.ID == ar.ID {
			return AccessRequest{}, false, ErrConflict
		}
		if o.SandboxID != ar.SandboxID || o.State != accessPending {
			continue
		}
		if slices.Equal(o.Hosts, ar.Hosts) {
			return cloneAccessRequest(o), false, nil
		}
		pending++
	}
	if limit > 0 && pending >= limit {
		return AccessRequest{}, false, ErrTooManyAccessRequests
	}
	ar.State, ar.DecidedAt = accessPending, nil
	if ar.CreatedAt.IsZero() {
		ar.CreatedAt = time.Now()
	}
	ar.CreatedAt = ar.CreatedAt.UTC()
	ar = cloneAccessRequest(ar)
	m.data.AccessRequests = append(m.data.AccessRequests, ar)
	m.addEvents(evs...)
	return cloneAccessRequest(ar), true, m.persist()
}

func (m *Memory) GetAccessRequest(ctx context.Context, id string) (AccessRequest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, o := range m.data.AccessRequests {
		if o.ID == id {
			return cloneAccessRequest(o), nil
		}
	}
	return AccessRequest{}, ErrNotFound
}

func (m *Memory) ListAccessRequests(ctx context.Context, q AccessRequestQuery) ([]AccessRequest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []AccessRequest{}
	for _, o := range m.data.AccessRequests {
		if o.OwnerID == q.OwnerID && (q.SandboxID == "" || o.SandboxID == q.SandboxID) && (q.State == "" || o.State == q.State) {
			out = append(out, cloneAccessRequest(o))
		}
	}
	sortAccessRequests(out)
	return out, nil
}

func (m *Memory) DecideAccessRequest(ctx context.Context, id, state string, at time.Time, evs ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.AccessRequests, func(o AccessRequest) bool { return o.ID == id })
	if i < 0 {
		return ErrNotFound
	}
	if m.data.AccessRequests[i].State != accessPending {
		return ErrConflict
	}
	at = at.UTC()
	m.data.AccessRequests[i].State, m.data.AccessRequests[i].DecidedAt = state, &at
	m.addEvents(evs...)
	return m.persist()
}

// dropAccessRequests removes those of a sandbox. Caller holds m.mu.
func (m *Memory) dropAccessRequests(sandboxID string) {
	m.data.AccessRequests = slices.DeleteFunc(m.data.AccessRequests, func(o AccessRequest) bool { return o.SandboxID == sandboxID })
}

// ---- SQL ----

// accessRequestsSchema is migration 21.
func accessRequestsSchema(pg bool) string {
	at := "INTEGER"
	if pg {
		at = "TIMESTAMPTZ"
	}
	return `
CREATE TABLE IF NOT EXISTS access_requests (
    id          TEXT PRIMARY KEY,
    owner_id    TEXT NOT NULL,
    sandbox_id  TEXT NOT NULL,
    hosts       TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL,
    created_at  ` + at + ` NOT NULL,
    decided_at  ` + at + `
);
CREATE INDEX IF NOT EXISTS access_requests_owner ON access_requests (owner_id, created_at);
CREATE INDEX IF NOT EXISTS access_requests_sandbox ON access_requests (sandbox_id, state);
`
}

const (
	accessRequestCols   = "id, owner_id, sandbox_id, hosts, reason, state, created_at, decided_at"
	insertAccessRequest = "INSERT INTO access_requests (" + accessRequestCols + ") VALUES (?, ?, ?, ?, ?, ?, ?, ?)"
)

func (s *SQL) accessRequestArgs(ar AccessRequest) ([]any, error) {
	hosts, err := json.Marshal(ar.Hosts)
	if err != nil {
		return nil, err
	}
	return []any{ar.ID, ar.OwnerID, ar.SandboxID, string(hosts), ar.Reason, ar.State, s.timeArg(ar.CreatedAt), s.timePtr(ar.DecidedAt)}, nil
}

func (s *SQL) CreateAccessRequest(ctx context.Context, ar AccessRequest, limit int, evs ...Event) (AccessRequest, bool, error) {
	ar.State, ar.DecidedAt = accessPending, nil
	if ar.CreatedAt.IsZero() {
		ar.CreatedAt = time.Now()
	}
	ar.CreatedAt = ar.CreatedAt.UTC()
	if ar.Hosts == nil {
		ar.Hosts = []string{}
	}
	args, err := s.accessRequestArgs(ar)
	if err != nil {
		return AccessRequest{}, false, err
	}
	hosts := args[3]
	got, made := ar, true
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		got, made = ar, true
		if err := s.txLock(ctx, tx, "access/"+ar.SandboxID); err != nil {
			return err
		}
		var live int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM sandboxes WHERE id = ? AND owner_id = ? AND deleted_at IS NULL"),
			ar.SandboxID, ar.OwnerID).Scan(&live); err != nil {
			return err
		}
		if live == 0 {
			return ErrNotFound
		}
		same, err := s.accessRequests(ctx, tx, "SELECT "+accessRequestCols+" FROM access_requests WHERE sandbox_id = ? AND state = ? AND hosts = ?",
			ar.SandboxID, accessPending, hosts)
		if err != nil {
			return err
		}
		if len(same) > 0 {
			got, made = same[0], false
			return nil
		}
		var pending int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM access_requests WHERE sandbox_id = ? AND state = ?"),
			ar.SandboxID, accessPending).Scan(&pending); err != nil {
			return err
		}
		if limit > 0 && pending >= limit {
			return ErrTooManyAccessRequests
		}
		_, err = tx.ExecContext(ctx, s.rebind(insertAccessRequest), args...)
		if isUniqueErr(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return s.addEvents(ctx, tx, evs...)
	})
	if err != nil {
		return AccessRequest{}, false, err
	}
	return got, made, nil
}

func (s *SQL) GetAccessRequest(ctx context.Context, id string) (AccessRequest, error) {
	l, err := s.accessRequests(ctx, nil, "SELECT "+accessRequestCols+" FROM access_requests WHERE id = ?", id)
	if err != nil {
		return AccessRequest{}, err
	}
	if len(l) == 0 {
		return AccessRequest{}, ErrNotFound
	}
	return l[0], nil
}

func (s *SQL) ListAccessRequests(ctx context.Context, q AccessRequestQuery) ([]AccessRequest, error) {
	query, args := "SELECT "+accessRequestCols+" FROM access_requests WHERE owner_id = ?", []any{q.OwnerID}
	if q.SandboxID != "" {
		query, args = query+" AND sandbox_id = ?", append(args, q.SandboxID)
	}
	if q.State != "" {
		query, args = query+" AND state = ?", append(args, q.State)
	}
	return s.accessRequests(ctx, nil, query, args...)
}

func (s *SQL) DecideAccessRequest(ctx context.Context, id, state string, at time.Time, evs ...Event) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.rebind("UPDATE access_requests SET state = ?, decided_at = ? WHERE id = ? AND state = ?"),
			state, s.timeArg(at), id, accessPending)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			return s.addEvents(ctx, tx, evs...)
		}
		var there int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM access_requests WHERE id = ?"), id).Scan(&there); err != nil {
			return err
		}
		if there == 0 {
			return ErrNotFound
		}
		return ErrConflict
	})
}

// accessRequests runs q in tx, or outside one when tx is nil.
func (s *SQL) accessRequests(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]AccessRequest, error) {
	var rows *sql.Rows
	var err error
	if tx != nil {
		rows, err = tx.QueryContext(ctx, s.rebind(q), args...)
	} else {
		rows, err = s.query(ctx, q, args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccessRequest{}
	for rows.Next() {
		var ar AccessRequest
		var hosts string
		var created, decided any
		if err := rows.Scan(&ar.ID, &ar.OwnerID, &ar.SandboxID, &hosts, &ar.Reason, &ar.State, &created, &decided); err != nil {
			return nil, fmt.Errorf("store: access requests: %w", err)
		}
		if err := json.Unmarshal([]byte(hosts), &ar.Hosts); err != nil {
			return nil, fmt.Errorf("store: access request %s: hosts: %w", ar.ID, err)
		}
		ar.CreatedAt, ar.DecidedAt = scanTime(created), scanTimePtr(decided)
		out = append(out, ar)
	}
	sortAccessRequests(out)
	return out, rows.Err()
}

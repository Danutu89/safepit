package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

var (
	errDisk = errors.New("disk I/O error")
	errBusy = errors.New("database is locked (5) (SQLITE_BUSY)")
)

// faults makes one step of the database fail. A step is what the driver is
// asked for: a connection, a BEGIN, a statement, a row, a COMMIT.
type faults struct {
	mu    sync.Mutex
	on    bool
	step  int
	first int // the first step that fails, from 1
	last  int // and the last one
	err   error
	then  func() // called when a step fails
}

// arm makes the steps from first to last fail with err, counted from now on.
func (f *faults) arm(first, last int, err error, then func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.on, f.step, f.first, f.last, f.err, f.then = true, 0, first, last, err, then
}

// disarm reports how many steps there were.
func (f *faults) disarm() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.on = false
	return f.step
}

func (f *faults) next() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.on {
		return nil
	}
	if f.step++; f.step < f.first || f.step > f.last {
		return nil
	}
	if f.then != nil {
		f.then()
	}
	return f.err
}

const always = 1 << 30

// faultyDriver is the SQLite driver with the faults of its database, which is
// told by its path.
type faultyDriver struct{ driver.Driver }

var faultsByPath sync.Map

func init() {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	sql.Register("sqlite-faulty", faultyDriver{db.Driver()})
}

func (d faultyDriver) Open(name string) (driver.Conn, error) {
	path, _, _ := strings.Cut(strings.TrimPrefix(name, "file:"), "?")
	v, ok := faultsByPath.Load(path)
	if !ok {
		return nil, fmt.Errorf("no faults for %s", path)
	}
	f := v.(*faults)
	if err := f.next(); err != nil {
		return nil, err
	}
	c, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultyConn{Conn: c, f: f}, nil
}

type faultyConn struct {
	driver.Conn
	f *faults
}

func (c *faultyConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.f.next(); err != nil {
		return nil, err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *faultyConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.f.next(); err != nil {
		return nil, err
	}
	r, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	return faultyRows{r, c.f}, nil
}

func (c *faultyConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	return nil, errors.New("the faulty driver doesn't fail prepared statements yet: add them")
}

func (c *faultyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.f.next(); err != nil {
		return nil, err
	}
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return faultyTx{tx, c.f}, nil
}

type faultyTx struct {
	driver.Tx
	f *faults
}

// Commit that fails leaves nothing behind, as when the disk is full.
func (t faultyTx) Commit() error {
	if err := t.f.next(); err != nil {
		t.Tx.Rollback()
		return err
	}
	return t.Tx.Commit()
}

type faultyRows struct {
	driver.Rows
	f *faults
}

func (r faultyRows) Next(dest []driver.Value) error {
	if err := r.f.next(); err != nil {
		return err
	}
	return r.Rows.Next(dest)
}

// faultyPath is where a database with faults may be opened.
func faultyPath(t *testing.T) (string, *faults) {
	path := filepath.Join(t.TempDir(), "safepit.db")
	f := &faults{}
	faultsByPath.Store(path, f)
	t.Cleanup(func() { faultsByPath.Delete(path) })
	return path, f
}

// seedAt is the time of what the database starts with; nothing in these tests
// looks at the clock.
var seedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// openFaulty returns a store that holds at least one row of everything, its
// faults, and a function that shows all it has on disk.
func openFaulty(t *testing.T) (*store.SQL, *faults, func() string) {
	t.Helper()
	path, f := faultyPath(t)
	s, err := store.OpenSQLiteWith("sqlite-faulty", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := t.Context()
	later := seedAt.Add(time.Hour)
	for _, err := range []error{
		s.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o1", Name: "ci", Hash: "h1", CreatedAt: seedAt}),
		s.UpsertNode(ctx, store.Node{ID: "n1", URL: "http://node", Runtime: "local", TokenHash: "th", State: "ready", LastHeartbeat: seedAt, CreatedAt: seedAt}),
		s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", VCPUs: 1, MemoryMiB: 512, CreatedAt: seedAt}),
		s.CreateSandbox(ctx, store.Sandbox{ID: "s1", OwnerID: "o1", TemplateID: "base", NodeID: "n1", State: "running", CreatedAt: seedAt}),
		s.PutSecret(ctx, store.Secret{OwnerID: "o1", Name: "gh", Domain: "github.com", CreatedAt: seedAt, UpdatedAt: seedAt}),
		s.PutAuthProfile(ctx, store.AuthProfile{OwnerID: "o1", Agent: "claude", Blob: "b1", CreatedAt: seedAt, UpdatedAt: seedAt}),
		s.CreateVolume(ctx, store.Volume{ID: "v1", OwnerID: "o1", Name: "v", NodeID: "n1", SizeMiB: 64, State: "ready"}, 0),
		s.CreateSnapshot(ctx, store.Snapshot{ID: "sn1", OwnerID: "o1", Name: "ready", NodeID: "n1", State: "creating"}, 0),
		s.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "create", Quantity: 1, At: seedAt}),
		s.CreateWebhook(ctx, store.Webhook{ID: "w1", OwnerID: "o1", URL: "https://example.com", Secret: "s", CreatedAt: seedAt, UpdatedAt: seedAt}, 10),
		s.AddDeliveries(ctx, []store.Delivery{{ID: "d1", WebhookID: "w1", EventID: "e1", OrderKey: "s1", NextAttempt: seedAt, CreatedAt: seedAt}}),
		s.CreateJoinToken(ctx, store.JoinToken{ID: "j1", TokenHash: "jh", CreatedAt: seedAt}),
		s.RegisterReplica(ctx, store.Replica{ID: "r1", InternalAddr: "/r1.sock", StartedAt: seedAt, HeartbeatAt: seedAt}, time.Time{}),
		s.ReplaceNodeRoutes(ctx, "r1", map[string]int{"n1": 1}, seedAt),
		s.SetSetting(ctx, "a", "1"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CreateAccessRequest(ctx, store.AccessRequest{ID: "a1", OwnerID: "o1", SandboxID: "s1", Hosts: []string{"a.com"}, CreatedAt: seedAt}, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.BeginCall(ctx, store.IdempotentCall{ID: "c1", Token: "t1", LockedUntil: later, ExpiresAt: later}, seedAt); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcquireLease(ctx, "reaper", "r1", time.Hour, seedAt); err != nil || !ok {
		t.Fatal(ok, err)
	}

	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return s, f, func() string {
		t.Helper()
		out, err := dumpSQLite(db)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

// dumpSQLite shows every row of every table.
func dumpSQLite(db *sql.DB) (string, error) {
	tables, err := queryAll(db, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, t := range tables {
		rows, err := queryAll(db, "SELECT * FROM "+t+" ORDER BY 1, 2")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%s\n  %s\n", t, strings.Join(rows, "\n  "))
	}
	return b.String(), nil
}

func queryAll(db *sql.DB, q string) ([]string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, strings.TrimSuffix(fmt.Sprintln(vals...), "\n"))
	}
	return out, rows.Err()
}

type storeOp struct {
	name string
	run  func(ctx context.Context, s *store.SQL) error
}

// second drops the first result of a store method.
func second[T any](_ T, err error) error { return err }

// writes change what openFaulty put there. Those with fixed times leave the
// same rows each time they run on it.
var writes = []storeOp{
	{"create API key", func(ctx context.Context, s *store.SQL) error {
		return s.CreateAPIKey(ctx, store.APIKey{ID: "k2", OwnerID: "o1", Hash: "h2", CreatedAt: seedAt})
	}},
	{"revoke API key", func(ctx context.Context, s *store.SQL) error { return s.RevokeAPIKey(ctx, "k1", seedAt) }},
	{"heartbeat", func(ctx context.Context, s *store.SQL) error {
		n, err := s.GetNode(ctx, "n1")
		if err != nil {
			return err
		}
		read := n
		n.LastHeartbeat, n.Sandboxes = seedAt.Add(time.Minute), 4
		ok, err := s.UpsertNodeIfNotRevoked(ctx, n, read)
		if err == nil && !ok {
			return errors.New("the heartbeat was refused")
		}
		return err
	}},
	{"revoke node token", func(ctx context.Context, s *store.SQL) error { return s.RevokeNodeToken(ctx, "n1", seedAt) }},
	{"rotate node token", func(ctx context.Context, s *store.SQL) error { return s.RequestNodeTokenRotation(ctx, "n1") }},
	{"create sandboxes", func(ctx context.Context, s *store.SQL) error {
		sb := store.Sandbox{ID: "s2", OwnerID: "o1", TemplateID: "base", NodeID: "n1", State: "running", CreatedAt: seedAt}
		sb2 := sb
		sb2.ID = "s3"
		return s.CreateSandboxesWithQuota(ctx, []store.Sandbox{sb, sb2}, store.Quota{Owner: 3})
	}},
	{"create sandbox", func(ctx context.Context, s *store.SQL) error {
		return s.CreateSandbox(ctx, store.Sandbox{ID: "s2", OwnerID: "o1", TemplateID: "base", State: "running"})
	}},
	{"update sandbox", func(ctx context.Context, s *store.SQL) error {
		return s.UpdateSandbox(ctx, store.Sandbox{ID: "s1", OwnerID: "o1", TemplateID: "base", State: "paused"})
	}},
	{"delete sandbox", func(ctx context.Context, s *store.SQL) error { return s.DeleteSandbox(ctx, "s1") }},
	{"lose sandbox", func(ctx context.Context, s *store.SQL) error { return second(s.MarkSandboxLost(ctx, "s1", "gone")) }},
	{"create snapshot", func(ctx context.Context, s *store.SQL) error {
		return s.CreateSnapshot(ctx, store.Snapshot{ID: "sn2", OwnerID: "o1", Name: "next", NodeID: "n1", State: "creating"}, 5)
	}},
	{"create volume", func(ctx context.Context, s *store.SQL) error {
		return s.CreateVolume(ctx, store.Volume{ID: "v2", OwnerID: "o1", Name: "next", NodeID: "n1", SizeMiB: 64, State: "creating"}, 5)
	}},
	{"acquire volume", func(ctx context.Context, s *store.SQL) error { return s.AcquireVolume(ctx, "v1", "s1") }},
	{"resize volume", func(ctx context.Context, s *store.SQL) error { return s.ResizeVolume(ctx, "v1", 128) }},
	{"mark volume", func(ctx context.Context, s *store.SQL) error { return s.SetVolumeState(ctx, "v1", "ready", "deleting") }},
	{"lease auth profile", func(ctx context.Context, s *store.SQL) error { return s.AcquireAuthLease(ctx, "o1", "claude", "s1") }},
	{"create access request", func(ctx context.Context, s *store.SQL) error {
		_, _, err := s.CreateAccessRequest(ctx, store.AccessRequest{ID: "a2", OwnerID: "o1", SandboxID: "s1", Hosts: []string{"b.com"}, CreatedAt: seedAt}, 5)
		return err
	}},
	{"decide access request", func(ctx context.Context, s *store.SQL) error {
		return s.DecideAccessRequest(ctx, "a1", "approved", seedAt)
	}},
	{"create webhook", func(ctx context.Context, s *store.SQL) error {
		return s.CreateWebhook(ctx, store.Webhook{ID: "w2", OwnerID: "o1", URL: "https://example.org", CreatedAt: seedAt, UpdatedAt: seedAt}, 5)
	}},
	{"delete webhook", func(ctx context.Context, s *store.SQL) error { return s.DeleteWebhook(ctx, "w1") }},
	{"add deliveries", func(ctx context.Context, s *store.SQL) error {
		return s.AddDeliveries(ctx, []store.Delivery{
			{ID: "d2", WebhookID: "w1", EventID: "e2", OrderKey: "s1", NextAttempt: seedAt, CreatedAt: seedAt},
			{ID: "d3", WebhookID: "w1", EventID: "e3", OrderKey: "s1", NextAttempt: seedAt, CreatedAt: seedAt},
		})
	}},
	{"create join token", func(ctx context.Context, s *store.SQL) error {
		return s.CreateJoinToken(ctx, store.JoinToken{ID: "j2", TokenHash: "jh2", CreatedAt: seedAt})
	}},
	{"consume join token", func(ctx context.Context, s *store.SQL) error {
		return second(s.ConsumeJoinToken(ctx, "jh", seedAt))
	}},
	{"revoke join token", func(ctx context.Context, s *store.SQL) error { return s.RevokeJoinToken(ctx, "j1", seedAt) }},
	{"register replica", func(ctx context.Context, s *store.SQL) error {
		return s.RegisterReplica(ctx, store.Replica{ID: "r2", InternalAddr: "/r2.sock", StartedAt: seedAt.Add(time.Hour), HeartbeatAt: seedAt.Add(time.Hour)}, seedAt.Add(time.Minute))
	}},
	{"heartbeat replica", func(ctx context.Context, s *store.SQL) error {
		return s.HeartbeatReplica(ctx, "r1", seedAt.Add(time.Minute))
	}},
	{"delete replica", func(ctx context.Context, s *store.SQL) error { return s.DeleteReplica(ctx, "r1") }},
	{"replace routes", func(ctx context.Context, s *store.SQL) error {
		return s.ReplaceNodeRoutes(ctx, "r1", map[string]int{"n1": 2, "n2": 1}, seedAt)
	}},
	{"take a free lease", func(ctx context.Context, s *store.SQL) error {
		return second(s.AcquireLease(ctx, "webhooks", "r1", time.Hour, seedAt))
	}},
	{"renew lease", func(ctx context.Context, s *store.SQL) error {
		return second(s.RenewLease(ctx, "reaper", "r1", 2*time.Hour, seedAt))
	}},
	{"count a request", func(ctx context.Context, s *store.SQL) error {
		_, _, err := s.AllowRate(ctx, "k1", seedAt, 60, 5)
		return err
	}},
	{"set a new setting", func(ctx context.Context, s *store.SQL) error { return second(s.SetSettingIfAbsent(ctx, "b", "2")) }},
	{"swap setting", func(ctx context.Context, s *store.SQL) error { return second(s.SwapSetting(ctx, "a", "1", "2")) }},
}

// Whichever step of a write fails, the caller hears of it and the database is
// as it was: no sandbox of a batch, no use of a join token, no revoked node
// that still has routes.
func TestFailedWritesChangeNothing(t *testing.T) {
	for _, op := range writes {
		t.Run(op.name, func(t *testing.T) {
			s, f, dump := openFaulty(t)
			before := dump()
			for step := 1; ; step++ {
				f.arm(step, step, errDisk, nil)
				err := op.run(t.Context(), s)
				if f.disarm() < step {
					if err != nil {
						t.Fatalf("without a fault: %v", err)
					}
					break
				}
				if !errors.Is(err, errDisk) {
					t.Fatalf("step %d failed, the caller got %v", step, err)
				}
				if after := dump(); after != before {
					t.Fatalf("step %d failed and left:\n%s\nit had:\n%s", step, after, before)
				}
			}
			if dump() == before {
				t.Fatal("the write changed nothing: it proves nothing")
			}
		})
	}
}

// Reads that break off are errors, not shorter lists.
func TestFailedReadsAreErrors(t *testing.T) {
	s, f, _ := openFaulty(t)
	for _, op := range []storeOp{
		{"API keys", func(ctx context.Context, s *store.SQL) error { return second(s.ListAPIKeys(ctx)) }},
		{"API key", func(ctx context.Context, s *store.SQL) error { return second(s.GetAPIKey(ctx, "k1")) }},
		{"nodes", func(ctx context.Context, s *store.SQL) error { return second(s.ListNodes(ctx)) }},
		{"templates", func(ctx context.Context, s *store.SQL) error { return second(s.ListTemplates(ctx)) }},
		{"sandbox", func(ctx context.Context, s *store.SQL) error { return second(s.GetSandbox(ctx, "s1")) }},
		{"sandboxes", func(ctx context.Context, s *store.SQL) error { return second(s.ListSandboxes(ctx, "o1")) }},
		{"sandboxes by node", func(ctx context.Context, s *store.SQL) error { return second(s.CountSandboxesByNode(ctx)) }},
		{"usage", func(ctx context.Context, s *store.SQL) error { return second(s.ListUsage(ctx, "s1")) }},
		{"secrets", func(ctx context.Context, s *store.SQL) error { return second(s.ListSecrets(ctx, "o1")) }},
		{"auth profile", func(ctx context.Context, s *store.SQL) error { return second(s.GetAuthProfile(ctx, "o1", "claude")) }},
		{"auth profiles", func(ctx context.Context, s *store.SQL) error { return second(s.ListAuthProfiles(ctx, "o1")) }},
		{"snapshot", func(ctx context.Context, s *store.SQL) error { return second(s.GetSnapshot(ctx, "o1", "ready")) }},
		{"snapshots", func(ctx context.Context, s *store.SQL) error { return second(s.ListSnapshots(ctx, "o1")) }},
		{"volume", func(ctx context.Context, s *store.SQL) error { return second(s.GetVolume(ctx, "o1", "v")) }},
		{"volumes", func(ctx context.Context, s *store.SQL) error { return second(s.ListVolumes(ctx, "o1")) }},
		{"access request", func(ctx context.Context, s *store.SQL) error { return second(s.GetAccessRequest(ctx, "a1")) }},
		{"access requests", func(ctx context.Context, s *store.SQL) error {
			return second(s.ListAccessRequests(ctx, store.AccessRequestQuery{OwnerID: "o1"}))
		}},
		{"webhooks", func(ctx context.Context, s *store.SQL) error { return second(s.ListWebhooks(ctx, "o1")) }},
		{"due deliveries", func(ctx context.Context, s *store.SQL) error { return second(s.DueDeliveries(ctx, seedAt, 10)) }},
		{"join tokens", func(ctx context.Context, s *store.SQL) error { return second(s.ListJoinTokens(ctx)) }},
		{"replicas", func(ctx context.Context, s *store.SQL) error { return second(s.ListReplicas(ctx, time.Time{})) }},
		{"routes", func(ctx context.Context, s *store.SQL) error {
			return second(s.ListNodeRoutes(ctx, "n1", "r2", seedAt, seedAt))
		}},
	} {
		t.Run(op.name, func(t *testing.T) {
			for step := 1; ; step++ {
				f.arm(step, step, errDisk, nil)
				err := op.run(t.Context(), s)
				if f.disarm() < step {
					if err != nil || step < 3 {
						t.Fatalf("without a fault: %v, after %d steps", err, step-1)
					}
					break
				}
				if !errors.Is(err, errDisk) {
					t.Fatalf("step %d failed, the caller got %v", step, err)
				}
			}
		})
	}
}

// A database another process holds for a moment is asked again, and the write
// is there once.
func TestBusyWritesAreDoneOnce(t *testing.T) {
	picked := 0
	for _, op := range writes {
		switch op.name {
		case "add deliveries", "consume join token", "count a request", "create access request", "replace routes", "heartbeat replica":
		default:
			continue
		}
		picked++
		t.Run(op.name, func(t *testing.T) {
			clean, _, dump := openFaulty(t)
			if err := op.run(t.Context(), clean); err != nil {
				t.Fatal(err)
			}
			want := withoutClock(dump())
			for step := 1; ; step++ {
				s, f, dump := openFaulty(t)
				f.arm(step, step, errBusy, nil)
				err := op.run(t.Context(), s)
				steps := f.disarm()
				if err != nil {
					t.Fatalf("busy at step %d: %v", step, err)
				}
				if got := withoutClock(dump()); got != want {
					t.Fatalf("busy at step %d left:\n%s\nwant:\n%s", step, got, want)
				}
				if steps < step {
					break
				}
			}
		})
	}
	if picked != 6 {
		t.Fatalf("%d writes, want 6: one was renamed", picked)
	}
}

// withoutClock drops the rows of openFaulty that hold the time of the clock.
func withoutClock(dump string) string {
	var out []string
	for part := range strings.SplitSeq(dump, "\n") {
		if strings.HasPrefix(part, "  s1 ") || strings.HasPrefix(part, "  sn1 ") || strings.HasPrefix(part, "  v1 ") {
			continue
		}
		out = append(out, part)
	}
	all := strings.Join(out, "\n")
	i, j := strings.Index(all, "schema_migrations"), strings.Index(all, "secrets")
	return all[:i] + all[j:]
}

// A database that stays busy is an error in the end, and nothing is written.
func TestBusyForGoodGivesUp(t *testing.T) {
	for _, name := range []string{"consume join token", "heartbeat replica"} { // in a transaction, and alone
		t.Run(name, func(t *testing.T) {
			s, f, dump := openFaulty(t)
			before := dump()
			f.arm(1, always, errBusy, nil)
			err := writeNamed(t, name).run(t.Context(), s)
			steps := f.disarm()
			if !errors.Is(err, errBusy) {
				t.Fatalf("err = %v, want the busy one", err)
			}
			if steps < 2 {
				t.Fatalf("it was asked %d times", steps)
			}
			if after := dump(); after != before {
				t.Fatalf("it left:\n%s\nit had:\n%s", after, before)
			}
		})
	}
}

func writeNamed(t *testing.T, name string) storeOp {
	t.Helper()
	for _, op := range writes {
		if op.name == name {
			return op
		}
	}
	t.Fatalf("no write named %q", name)
	return storeOp{}
}

// Nobody waits for a busy database after the caller left.
func TestBusyStopsWithItsCaller(t *testing.T) {
	for _, name := range []string{"consume join token", "heartbeat replica"} {
		steps := 3 // BEGIN, a statement, COMMIT
		if name == "heartbeat replica" {
			steps = 1
		}
		for step := 1; step <= steps; step++ {
			t.Run(fmt.Sprintf("%s step %d", name, step), func(t *testing.T) {
				s, f, dump := openFaulty(t)
				before := dump()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				f.arm(step, always, errBusy, cancel)
				err := writeNamed(t, name).run(ctx, s)
				if n := f.disarm(); n != step {
					t.Errorf("the database was asked again: %d steps, want %d", n, step)
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want canceled", err)
				}
				if after := dump(); after != before {
					t.Fatalf("it left:\n%s\nit had:\n%s", after, before)
				}
			})
		}
	}
}

// Opening waits for a busy database and says when it can't be opened. What a
// failed start leaves is opened by the next one.
func TestOpenWithFaults(t *testing.T) {
	path, f := faultyPath(t)
	open := func(first, last int, err error) (int, error) {
		f.arm(first, last, err, nil)
		s, err := store.OpenSQLiteWith("sqlite-faulty", path)
		steps := f.disarm()
		if err == nil {
			defer s.Close()
			if l, err := s.ListSandboxes(t.Context(), ""); err != nil || len(l) != 0 {
				t.Fatalf("the opened store: %v %v", l, err)
			}
		}
		return steps, err
	}
	// The first steps are the connection and the pragmas, then the migrations.
	for _, step := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 20, 40} {
		if _, err := open(step, step, errDisk); !errors.Is(err, errDisk) {
			t.Fatalf("step %d failed, open returned %v", step, err)
		}
	}
	if _, err := open(1, always, errBusy); !errors.Is(err, errBusy) {
		t.Fatalf("a database that stays busy: %v", err)
	}
	if _, err := open(2, always, errBusy); !errors.Is(err, errBusy) {
		t.Fatalf("a database that stays busy after the connection: %v", err)
	}
	for step := 1; step <= 8; step++ {
		if _, err := open(step, step, errBusy); err != nil {
			t.Fatalf("busy at step %d: %v", step, err)
		}
	}
	// All the migrations are one step: a new database whose migration fails
	// has none of them, wherever it failed.
	for step := 1; ; step++ {
		path, f = faultyPath(t)
		if steps, err := open(step, step, errDisk); steps < step {
			if err != nil {
				t.Fatal(err)
			}
			if step < 40 {
				t.Fatalf("a new database was made in %d steps", steps)
			}
			return
		} else if err == nil {
			continue // a fault that opening gets over
		}
		db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		tables, err := queryAll(db, "SELECT name FROM sqlite_master")
		db.Close()
		if err != nil || len(tables) != 0 {
			t.Fatalf("step %d failed and left %v (%v)", step, tables, err)
		}
	}
}

// PruneHistory goes in steps: one that fails is an error, with what was
// deleted until then, and the next run does the rest.
func TestPruneHistoryFails(t *testing.T) {
	s, f, _ := openFaulty(t)
	if err := s.DeleteSandbox(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(time.Hour)
	var total store.Pruned
	for step := 1; ; step++ {
		if step > 100 {
			t.Fatal("it never finished")
		}
		f.arm(step, step, errDisk, nil)
		got, err := s.PruneHistory(t.Context(), before)
		total.Usage += got.Usage
		total.Sandboxes += got.Sandboxes
		if f.disarm() < step {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, errDisk) {
			t.Fatalf("step %d failed, the caller got %v", step, err)
		}
	}
	if total != (store.Pruned{Usage: 1, Sandboxes: 1}) {
		t.Fatalf("pruned %+v in all, want one of each, counted once", total)
	}
}

func TestPruneHistoryStopsWithItsCaller(t *testing.T) {
	s, _, dump := openFaulty(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := dump()
	if _, err := s.PruneHistory(ctx, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	if dump() != before {
		t.Fatal("it deleted something")
	}
}

const legacyState = `{
	"api_keys": {"h1": {"id": "k1", "owner_id": "o1", "name": "ci", "hash": "h1"}},
	"nodes": {"n1": {"id": "n1", "url": "http://node", "runtime": "local", "state": "ready", "token_hash": "th"}},
	"templates": {"base": {"id": "base", "name": "Base", "vcpus": 3, "memory_mib": 256}},
	"sandboxes": {"s1": {"id": "s1", "owner_id": "o1", "template_id": "base", "node_id": "n1", "state": "paused", "metadata": {"task": "x"}}},
	"usage_events": [{"id": 7, "sandbox_id": "s1", "owner_id": "o1", "kind": "create"}, {"sandbox_id": "s1", "owner_id": "o1", "kind": "exec", "quantity": 4}],
	"join_tokens": {"j1": {"id": "j1", "token_hash": "jh", "max_uses": 2, "uses": 1}},
	"secrets": [{"owner_id": "o1", "name": "gh", "domain": "github.com", "value": "sealed"}],
	"auth_profiles": [{"owner_id": "o1", "agent": "claude", "blob": "b1", "created_at": "2026-01-02T03:04:05Z", "updated_at": "2026-01-02T03:04:05Z"}],
	"webhooks": [{"id": "w1", "owner_id": "o1", "url": "https://example.com", "secret": "s", "created_at": "2026-01-02T03:04:05Z", "updated_at": "2026-01-02T03:04:05Z"}],
	"snapshots": [{"id": "sn1", "owner_id": "o1", "name": "ready", "node_id": "n1", "state": "ready"}],
	"access_requests": [{"id": "a1", "owner_id": "o1", "sandbox_id": "s1", "hosts": ["a.com"], "state": "pending", "created_at": "2026-01-02T03:04:05Z"}]
}`

func writeLegacyState(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A state file from before some fields existed: what it lacks gets a value
// that makes sense, and all it holds is there after.
func TestImportFillsWhatAnOldStateLacks(t *testing.T) {
	stores := map[string]func(t *testing.T) store.Store{
		"sqlite": func(t *testing.T) store.Store {
			s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		"memory": func(t *testing.T) store.Store { return store.NewMemory() },
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := open(t)
			defer s.Close()
			path := writeLegacyState(t, legacyState)
			start := time.Now().Add(-time.Second)
			if err := store.ImportStateFile(ctx, s, path); err != nil {
				t.Fatal(err)
			}
			if k, err := s.LookupAPIKey(ctx, "h1"); err != nil || k.ID != "k1" || k.CreatedAt.Before(start) {
				t.Errorf("key: %+v %v", k, err)
			}
			if n, err := s.GetNode(ctx, "n1"); err != nil || n.CreatedAt.Before(start) {
				t.Errorf("node: %+v %v", n, err)
			}
			if tpl, err := s.GetTemplate(ctx, "base"); err != nil || tpl.VCPUs != 3 || tpl.MemoryMiB != 256 {
				t.Errorf("template: %+v %v", tpl, err)
			}
			if sb, err := s.GetSandbox(ctx, "s1"); err != nil || sb.State != "paused" || sb.Metadata["task"] != "x" {
				t.Errorf("sandbox: %+v %v", sb, err)
			}
			if l, err := s.ListSecrets(ctx, "o1"); err != nil || len(l) != 1 || l[0].Value != "sealed" {
				t.Errorf("secrets: %+v %v", l, err)
			}
			if p, err := s.GetAuthProfile(ctx, "o1", "claude"); err != nil || p.Blob != "b1" || !p.CreatedAt.Equal(seedAt) {
				t.Errorf("auth profile: %+v %v", p, err)
			}
			if w, err := s.GetWebhook(ctx, "w1"); err != nil || w.URL != "https://example.com" {
				t.Errorf("webhook: %+v %v", w, err)
			}
			if sn, err := s.GetSnapshot(ctx, "o1", "ready"); err != nil || sn.ID != "sn1" {
				t.Errorf("snapshot: %+v %v", sn, err)
			}
			if ar, err := s.GetAccessRequest(ctx, "a1"); err != nil || len(ar.Hosts) != 1 || ar.Hosts[0] != "a.com" || !ar.CreatedAt.Equal(seedAt) {
				t.Errorf("access request: %+v %v", ar, err)
			}
			if j, err := s.(store.JoinTokenStore).GetJoinToken(ctx, "j1"); err != nil || j.Uses != 1 || j.MaxUses != 2 {
				t.Errorf("join token: %+v %v", j, err)
			}
			// New usage goes after the old.
			if err := s.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "destroy", Quantity: 1}); err != nil {
				t.Fatal(err)
			}
			l, err := s.ListUsage(ctx, "s1")
			if err != nil || len(l) != 3 {
				t.Fatalf("usage: %+v %v", l, err)
			}
			for _, e := range l {
				if e.Kind == "destroy" && e.ID <= 7 {
					t.Errorf("a new event has id %d, an old one 7", e.ID)
				}
			}
			if _, err := os.Stat(path + ".imported"); err != nil {
				t.Errorf("the imported file: %v", err)
			}
		})
	}
}

// An import that fails at any step leaves the database empty and the file in
// place, so that the next start tries again.
func TestImportThatFailsCanRunAgain(t *testing.T) {
	path := writeLegacyState(t, legacyState)
	dbPath, f := faultyPath(t)
	s, err := store.OpenSQLiteWith("sqlite-faulty", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	before, err := dumpSQLite(db)
	if err != nil {
		t.Fatal(err)
	}
	for step := 1; ; step++ {
		f.arm(step, step, errDisk, nil)
		err := store.ImportStateFile(t.Context(), s, path)
		if f.disarm() < step {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, errDisk) {
			t.Fatalf("step %d failed, the import returned %v", step, err)
		}
		if after, err := dumpSQLite(db); err != nil || after != before {
			t.Fatalf("step %d failed and left (%v):\n%s", step, err, after)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("step %d failed and the state file is gone: %v", step, err)
		}
	}
	if _, err := s.GetSandbox(t.Context(), "s1"); err != nil {
		t.Fatalf("after the import that worked: %v", err)
	}
}

func TestImportRefusesABadStateFile(t *testing.T) {
	s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	broken := writeLegacyState(t, `{"api_keys": {`)
	if err := store.ImportStateFile(t.Context(), s, broken); err == nil || !strings.Contains(err.Error(), broken) {
		t.Errorf("a broken file: %v, want an error that names it", err)
	}
	if _, err := os.Stat(broken); err != nil {
		t.Errorf("the broken file was moved: %v", err)
	}
	if err := store.ImportStateFile(t.Context(), s, t.TempDir()); err == nil {
		t.Error("a directory was imported")
	}
	// A store of another kind can't take it.
	other := struct{ store.Store }{store.NewMemory()}
	good := writeLegacyState(t, legacyState)
	if err := store.ImportStateFile(t.Context(), other, good); err == nil {
		t.Error("a store that can't import took the file")
	}
	if _, err := os.Stat(good); err != nil {
		t.Errorf("the file that wasn't imported was moved: %v", err)
	}
}

// Metadata or hosts that somebody broke in the database are an error, not a
// sandbox without them.
func TestBrokenRowsAreErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safepit.db")
	s, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if err := s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"broken", "empty", "blob"} {
		if err := s.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: id, TemplateID: "base", State: "running", Metadata: map[string]string{"a": "b"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CreateAccessRequest(ctx, store.AccessRequest{ID: "a1", OwnerID: "broken", SandboxID: "broken", Hosts: []string{"a.com"}}, 0); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`UPDATE sandboxes SET metadata = '{"a":' WHERE id = 'broken'`,
		`UPDATE sandboxes SET metadata = '' WHERE id = 'empty'`,
		`UPDATE sandboxes SET metadata = CAST('{"a":"c"}' AS BLOB) WHERE id = 'blob'`,
		`UPDATE access_requests SET hosts = 'a.com'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if sb, err := s.GetSandbox(ctx, "broken"); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Errorf("broken metadata: %+v %v", sb, err)
	}
	if l, err := s.ListSandboxes(ctx, "broken"); err == nil {
		t.Errorf("a list with broken metadata: %+v", l)
	}
	for id, want := range map[string]string{"empty": "", "blob": "c"} {
		if sb, err := s.GetSandbox(ctx, id); err != nil || sb.Metadata["a"] != want {
			t.Errorf("%s metadata: %+v %v, want a = %q", id, sb.Metadata, err, want)
		}
	}
	if ar, err := s.GetAccessRequest(ctx, "a1"); err == nil || !strings.Contains(err.Error(), "a1") {
		t.Errorf("broken hosts: %+v %v, want an error that names the request", ar, err)
	}
}

// The file store says when it can't write, or read, its file.
func TestFileStoreErrors(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	key := store.APIKey{ID: "k1", OwnerID: "o1", Hash: "h1"}
	path := filepath.Join(dir, "state.json")
	m, err := store.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateAPIKey(t.Context(), key); err == nil {
		t.Error("a key that wasn't saved was reported as created")
	}
	if _, err := store.OpenFile(blocker + "/state.json"); err == nil {
		t.Error("opened a file below a file")
	}
	if _, err := store.OpenFile(dir); err == nil {
		t.Error("opened a directory")
	}
	if _, err := store.OpenFile(blocker); err == nil {
		t.Error("opened an empty file as a state")
	}
	deep := filepath.Join(dir, "later", "state.json")
	if m, err = store.OpenFile(deep); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(deep), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateAPIKey(t.Context(), key); err == nil {
		t.Error("a key without a directory for its file was reported as created")
	}
}

func TestOpenSQLiteRefusesWhatIsNotADatabase(t *testing.T) {
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"no path":           "",
		"not a database":    junk,
		"below a file":      filepath.Join(junk, "safepit.db"),
		"deeper below that": filepath.Join(junk, "data", "safepit.db"),
	} {
		if s, err := store.OpenSQLite(path); err == nil {
			s.Close()
			t.Errorf("%s: opened", name)
		}
	}
	if b, err := os.ReadFile(junk); err != nil || !strings.HasPrefix(string(b), "not a database") {
		t.Errorf("the file that isn't a database was changed: %v", err)
	}
}

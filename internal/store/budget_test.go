package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// dbCost is what the gateway asked of its database.
type dbCost struct{ statements, rows, writes int64 }

func (c dbCost) sub(o dbCost) dbCost {
	return dbCost{c.statements - o.statements, c.rows - o.rows, c.writes - o.writes}
}

var dbCount struct{ statements, rows, writes atomic.Int64 }

func dbNow() dbCost {
	return dbCost{dbCount.statements.Load(), dbCount.rows.Load(), dbCount.writes.Load()}
}

// countingDriver is the SQLite driver, counting statements, rows read and
// commits. It works below the store, so it also sees what a method added
// later does.
type countingDriver struct{ driver.Driver }

func init() {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	sql.Register("sqlite-counting", countingDriver{db.Driver()})
}

func (d countingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: c}, nil
}

type countingConn struct {
	driver.Conn
	inTx bool
}

// wrote counts a statement outside a transaction: it is a commit of its own.
// Within one, only the COMMIT is.
func (c *countingConn) wrote() {
	if !c.inTx {
		dbCount.writes.Add(1)
	}
}

func (c *countingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	dbCount.statements.Add(1)
	c.wrote()
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *countingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	dbCount.statements.Add(1)
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), "SELECT") {
		c.wrote()
	}
	r, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	return countingRows{r}, nil
}

func (c *countingConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	return nil, errors.New("the counting driver doesn't count prepared statements yet: add them")
}

func (c *countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx = true
	return &countingTx{Tx: tx, c: c}, nil
}

type countingTx struct {
	driver.Tx
	c *countingConn
}

func (t *countingTx) Commit() error {
	t.c.inTx = false
	dbCount.writes.Add(1)
	return t.Tx.Commit()
}

func (t *countingTx) Rollback() error {
	t.c.inTx = false
	return t.Tx.Rollback()
}

type countingRows struct{ driver.Rows }

func (r countingRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil {
		dbCount.rows.Add(1)
	}
	return err
}

// TestDatabaseBudget holds what each API request may ask of the database. A
// commit is an fsync with SQLite and a round trip with Postgres, so these
// numbers decide what the gateway costs; wall time is left to `make bench`.
// They are ceilings: lower them when a change makes a request cheaper, and
// raise one only together with the reason why.
func TestDatabaseBudget(t *testing.T) {
	st, err := store.OpenSQLiteWith("sqlite-counting", filepath.Join(t.TempDir(), "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw, err := gateway.New(gateway.Config{Store: st, Domain: "test.local", JoinToken: "jt", ReaperInterval: -1, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gws := httptest.NewServer(gw.Handler())
	defer gws.Close()

	rt, err := runtime.NewLocal("") // a short path: it holds sockets
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{ID: "n1", Runtime: rt, Snapshots: snaps, Capacity: 100, Logger: quiet})
	defer n.Close()
	ns := httptest.NewServer(n.Handler())
	defer ns.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: gws.URL, JoinToken: "jt", AdvertiseURL: ns.URL}); err != nil {
		t.Fatal(err)
	}
	key, err := gw.CreateAPIKey(ctx, "o1", "test")
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path, body string, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, gws.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := gws.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, bytes.TrimSpace(b))
		}
		return b
	}
	sandbox := func(b []byte) string {
		t.Helper()
		var sb proto.Sandbox
		if err := json.Unmarshal(b, &sb); err != nil || sb.ID == "" {
			t.Fatalf("no sandbox in %s: %v", b, err)
		}
		return sb.ID
	}

	// The cheapest of a few rounds: a heartbeat may fall in one of them.
	requests := []string{"create", "get", "exec", "write", "pause", "resume", "fork", "list", "destroy"}
	measure := func() map[string]dbCost {
		best := map[string]dbCost{}
		for range 4 {
			var id string
			var forks []string
			for _, r := range requests {
				before := dbNow()
				switch r {
				case "create":
					id = sandbox(do("POST", "/v1/sandboxes", `{}`, http.StatusCreated))
				case "get":
					do("GET", "/v1/sandboxes/"+id, "", http.StatusOK)
				case "exec":
					do("POST", "/v1/sandboxes/"+id+"/exec", `{"cmd":["true"]}`, http.StatusOK)
				case "write":
					do("PUT", "/v1/sandboxes/"+id+"/files?path=f", "x", http.StatusOK)
				case "pause":
					do("POST", "/v1/sandboxes/"+id+"/pause", "", http.StatusOK)
				case "resume":
					do("POST", "/v1/sandboxes/"+id+"/resume", "", http.StatusOK)
				case "fork":
					forks = append(forks, sandbox(do("POST", "/v1/sandboxes/"+id+"/fork", "", http.StatusCreated)))
				case "list":
					do("GET", "/v1/sandboxes", "", http.StatusOK)
				case "destroy":
					do("DELETE", "/v1/sandboxes/"+id, "", http.StatusNoContent)
				}
				got := dbNow().sub(before)
				b, ok := best[r]
				if !ok {
					b = got
				}
				best[r] = dbCost{min(b.statements, got.statements), min(b.rows, got.rows), min(b.writes, got.writes)}
			}
			for _, f := range forks {
				do("DELETE", "/v1/sandboxes/"+f, "", http.StatusNoContent)
			}
		}
		return best
	}

	alone := measure()
	const others = 40
	for i := range others {
		if err := st.CreateSandbox(ctx, store.Sandbox{ID: "other-" + strconv.Itoa(i), OwnerID: "o2", TemplateID: "base",
			NodeID: "gone", Runtime: "local", State: proto.StateHibernated, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	crowded := measure()

	budget := map[string]struct {
		dbCost
		more int64 // rows read when there are sandboxes of others, however many
	}{
		// One of the reads is what the owner has and may have. What writes events
		// asks first whether anybody follows them.
		"create": {dbCost{statements: 11, rows: 6, writes: 3}, 1}, // the count of their node
		// What it used, and until its first heartbeat whether its node counts.
		"get":    {dbCost{statements: 4, rows: 4, writes: 0}, 0},
		"exec":   {dbCost{statements: 3, rows: 3, writes: 1}, 0},
		"write":  {dbCost{statements: 2, rows: 2, writes: 0}, 0},
		"pause":  {dbCost{statements: 5, rows: 4, writes: 2}, 0},
		"resume": {dbCost{statements: 5, rows: 4, writes: 2}, 0},
		// One of the reads is what the owner has and may have.
		"fork": {dbCost{statements: 11, rows: 7, writes: 3}, 1},
		// One of the reads is for those that wait for a free place.
		"list": {dbCost{statements: 3, rows: 3, writes: 0}, 0},
		// Two of the writes are the mark that tells every replica that this
		// sandbox is being deleted, not lost, and its removal. The removal takes
		// the tokens bound to the sandbox along: a statement, not a write more.
		// So do its access requests, and its row in the queue: two more statements.
		// The last write is what came into it and left it, which any call makes more
		// than nothing.
		"destroy": {dbCost{statements: 11, rows: 4, writes: 5}, 0},
	}
	for _, r := range requests {
		b := budget[r]
		a, c := alone[r], crowded[r]
		t.Logf("%-8s %+v, and with %d other sandboxes %+v", r, a, others, c)
		if a.statements > b.statements || a.rows > b.rows || a.writes > b.writes {
			t.Errorf("%s costs %+v, more than its budget %+v", r, a, b.dbCost)
		}
		if grown := c.rows - a.rows; grown > b.more {
			t.Errorf("%s reads %d more rows with %d sandboxes of others, more than %d", r, grown, others, b.more)
		}
		if c.statements > b.statements || c.writes > b.writes {
			t.Errorf("%s costs %+v with %d sandboxes of others, more than its budget %+v", r, c, others, b.dbCost)
		}
	}
}

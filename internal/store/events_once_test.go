package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

func pgOpen(t testing.TB, dsn string) *store.SQL {
	t.Helper()
	st, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// withEvents makes st record events, and the node n1 and the template base.
func withEvents(t testing.TB, st store.Store) {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	for _, err := range []error{
		st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_1", Hash: "h", CreatedAt: now}),
		st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", TokenHash: "h", LastHeartbeat: now, CreatedAt: now}),
		st.UpsertNode(ctx, store.Node{ID: "n2", Runtime: "local", TokenHash: "h2", LastHeartbeat: now, CreatedAt: now}),
		st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func onNode(id string) store.Sandbox {
	return store.Sandbox{ID: id, OwnerID: "o", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running", CreatedAt: time.Now().UTC()}
}

func stateEvent(id, sandbox, state string) store.Event {
	return store.Event{ID: id, Type: "sandbox." + state, OwnerID: "o", SandboxID: sandbox, State: state, At: time.Now().UTC(), Data: "{}"}
}

// Everybody who adds an event waits for the row of event_stream. A change that
// holds it for some round trips bounds how many sandboxes can start in a
// second, however large the database is.
func TestPostgresAChangeAndItsEventAreOneRoundTrip(t *testing.T) {
	p := storetest.NewPGProxy(t, postgresSchema(t))
	st, ctx := pgOpen(t, p.DSN), t.Context()
	withEvents(t, st)
	never := time.Now().Add(time.Hour)
	n := 0
	ev := func(id, state string) store.Event { n++; return stateEvent(fmt.Sprintf("%s-%d", id, n), id, state) }
	for name, c := range map[string]struct {
		trips int64
		do    func(id string) error
	}{
		"update":           {1, func(id string) error { return st.UpdateSandbox(ctx, onNode(id), ev(id, "running")) }},
		"update, 2 events": {1, func(id string) error { return st.UpdateSandbox(ctx, onNode(id), ev(id, "creating"), ev(id, "running")) }},
		"lost": {1, func(id string) error {
			ok, err := st.MarkSandboxLost(ctx, id, "why", ev(id, "lost"))
			if !ok && err == nil {
				err = errors.New("it was not marked")
			}
			return err
		}},
		"run": {1, func(id string) error {
			return st.SetSandboxRun(ctx, id, store.RunChange{To: "{}", End: &never, Events: []store.Event{ev(id, "")}})
		}},
		// In a transaction with more to do: one for all that an event takes.
		"delete": {7, func(id string) error { return st.DeleteSandbox(ctx, id, ev(id, "destroyed")) }},
	} {
		t.Run(name, func(t *testing.T) {
			var took int64
			for i := range 3 { // the first ones prepare the statements
				id := fmt.Sprintf("%s %d", name, i)
				if err := st.CreateSandbox(ctx, onNode(id)); err != nil {
					t.Fatal(err)
				}
				before := p.Trips()
				if err := c.do(id); err != nil {
					t.Fatal(err)
				}
				took = p.Trips() - before
			}
			if took != c.trips {
				t.Errorf("%d round trips, want %d", took, c.trips)
			}
		})
	}
}

// waitedFor returns once somebody waits for what tx holds.
func waitedFor(t *testing.T, db *sql.DB, tx *sql.Tx) {
	t.Helper()
	var pid int
	if err := tx.QueryRow("SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	until(t, "it waits", func() bool {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", pid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	})
}

// A change that had to wait for another one goes on from what that one left:
// its conditions hold for the new row, and its event comes after.
func TestPostgresAChangeThatWaited(t *testing.T) {
	dsn := postgresSchema(t)
	st, ctx := pgOpen(t, dsn), t.Context()
	withEvents(t, st)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, c := range []struct {
		name  string
		first string // by somebody else, with the id as $1
		then  func(id string, ev store.Event) error
		found bool
		check func(sb store.Sandbox) bool
	}{
		{"another column", "UPDATE sandboxes SET name = 'new' WHERE id = $1", func(id string, ev store.Event) error {
			return st.UpdateSandbox(ctx, onNode(id), ev)
		}, true, func(sb store.Sandbox) bool { return sb.Name == "new" && sb.State == "running" }},
		{"moved", "UPDATE sandboxes SET moves = 1, node_id = 'n2', state = 'paused' WHERE id = $1", func(id string, ev store.Event) error {
			return st.UpdateSandbox(ctx, onNode(id), ev)
		}, true, func(sb store.Sandbox) bool { return sb.NodeID == "n2" && sb.State == "paused" }},
		{"deleted", "UPDATE sandboxes SET deleted_at = now() WHERE id = $1", func(id string, ev store.Event) error {
			return st.UpdateSandbox(ctx, onNode(id), ev)
		}, false, nil},
		{"a condition that no longer holds", "UPDATE sandboxes SET run = 'other' WHERE id = $1", func(id string, ev store.Event) error {
			return st.SetSandboxRun(ctx, id, store.RunChange{To: "mine", Events: []store.Event{ev}})
		}, false, func(sb store.Sandbox) bool { return sb.Run == "other" && sb.ToldAt == 0 }},
		{"a condition that holds since", "UPDATE sandboxes SET state = 'paused' WHERE id = $1", func(id string, ev store.Event) error {
			_, err := st.MarkSandboxLost(ctx, id, "why", ev)
			return err
		}, true, func(sb store.Sandbox) bool { return sb.State == "lost" }},
		{"other events", "WITH s AS (UPDATE event_stream SET last = last + 5) SELECT $1::text", func(id string, ev store.Event) error {
			return st.UpdateSandbox(ctx, onNode(id), ev)
		}, true, func(sb store.Sandbox) bool { return sb.State == "running" }},
		{"both", "WITH s AS (UPDATE event_stream SET last = last + 3) UPDATE sandboxes SET name = 'both' WHERE id = $1", func(id string, ev store.Event) error {
			return st.UpdateSandbox(ctx, onNode(id), ev)
		}, true, func(sb store.Sandbox) bool { return sb.Name == "both" }},
	} {
		id := fmt.Sprint("sb", i)
		if err := st.CreateSandbox(ctx, onNode(id)); err != nil {
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() // one that stays open keeps the schema from being dropped
		if _, err := tx.Exec(c.first, id); err != nil {
			t.Fatal(c.name, err)
		}
		var last int64 // as the other one leaves it
		if err := tx.QueryRow("SELECT last FROM event_stream").Scan(&last); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		ev := stateEvent("evt"+id, id, "running")
		go func() { done <- c.then(id, ev) }()
		waitedFor(t, db, tx)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; (err == nil) != c.found || err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v", c.name, err)
		}
		sb, err := st.GetSandbox(ctx, id)
		if c.check != nil && (err != nil || !c.check(sb)) {
			t.Errorf("%s: %+v %v", c.name, sb, err)
		}
		now, err := st.LastEvent(ctx)
		if err != nil {
			t.Fatal(err)
		}
		page, err := st.ListEvents(ctx, store.EventQuery{After: last, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if !c.found {
			if now != last || len(page.Events) > 0 {
				t.Errorf("%s: an event without its change: %+v", c.name, page.Events)
			}
			continue
		}
		if now != last+1 || len(page.Events) != 1 || page.Events[0].ID != ev.ID || page.Events[0].Cursor != now || sb.ToldAt != now || sb.ToldState != "running" {
			t.Errorf("%s: the cursor is %d after %d, told %q at %d: %+v", c.name, now, last, sb.ToldState, sb.ToldAt, page.Events)
		}
	}
}

// Two gateways change the same few sandboxes in every way there is, while
// readers follow. The cursors that a reader gets have no hole: whoever read up
// to one has all that came before it.
func TestPostgresNobodyMissesAnEvent(t *testing.T) {
	dsn := postgresSchema(t)
	gws := []*store.SQL{pgOpen(t, dsn), pgOpen(t, dsn)}
	ctx := t.Context()
	withEvents(t, gws[0])
	const boxes, writers, each = 4, 12, 60
	for b := range boxes {
		if err := gws[0].CreateSandbox(ctx, onNode(fmt.Sprint("sb", b))); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	made := map[string]bool{} // the events of changes that were done
	var writing, reading sync.WaitGroup
	for w := range writers {
		writing.Add(1)
		go func() {
			defer writing.Done()
			st := gws[w%2]
			for i := range each {
				id := fmt.Sprint("sb", (w+i)%boxes)
				a, b := stateEvent(fmt.Sprintf("e%d_%d_a", w, i), id, "paused"), stateEvent(fmt.Sprintf("e%d_%d_b", w, i), id, "running")
				var err error
				evs := []store.Event{a, b}
				switch (w + i) % 4 {
				case 0, 1:
					err = st.UpdateSandbox(ctx, onNode(id), evs...)
				case 2:
					err = st.AddNodeEvents(ctx, "n1", evs)
				case 3: // of those that come at once only one finds what it read
					sb, gerr := st.GetSandbox(ctx, id)
					if gerr != nil {
						t.Error(gerr)
						return
					}
					err = st.SetSandboxRun(ctx, id, store.RunChange{From: sb.Run, To: a.ID, Events: evs})
					if errors.Is(err, store.ErrNotFound) {
						continue
					}
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				made[a.ID], made[b.ID] = true, true
				mu.Unlock()
			}
		}()
	}
	written := make(chan struct{})
	go func() { writing.Wait(); close(written) }()
	for r := range 3 {
		reading.Add(1)
		go func() {
			defer reading.Done()
			seen := map[string]bool{}
			told := map[string]store.Event{}
			for after := int64(0); ; {
				over := false
				select {
				case <-written:
					over = true
				default:
				}
				p, err := gws[r%2].ListEvents(ctx, store.EventQuery{After: after, Limit: 5 + 20*r})
				if err != nil {
					t.Error(err)
					return
				}
				for _, ev := range p.Events {
					if after++; ev.Cursor != after || seen[ev.ID] {
						t.Errorf("reader %d got %s at %d, want what is at %d", r, ev.ID, ev.Cursor, after)
						return
					}
					seen[ev.ID] = true
					told[ev.SandboxID] = ev
				}
				if p.Cursor != after {
					t.Errorf("reader %d: go on from %d, with events up to %d", r, p.Cursor, after)
					return
				}
				if over && !p.More {
					break
				}
			}
			if len(seen) != len(made) {
				t.Errorf("reader %d: %d events, %d were made", r, len(seen), len(made))
			}
			for id, ev := range told {
				if sb, err := gws[0].GetSandbox(ctx, id); err != nil || sb.ToldAt != ev.Cursor || sb.ToldState != ev.State {
					t.Errorf("%s: told %q at %d (%v), the last event is %q at %d", id, sb.ToldState, sb.ToldAt, err, ev.State, ev.Cursor)
				}
			}
		}()
	}
	reading.Wait()
}

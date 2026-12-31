package store_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// nodeOf200 is a gateway on st whose node n1 has the running sandboxes
// sb_000 to sb_199. send has the node tell of each of them once.
func nodeOf200(t testing.TB, st store.Store) (send func(round string)) {
	t.Helper()
	ctx, now := t.Context(), time.Now().UTC()
	gw, err := gateway.New(gateway.Config{Store: st, Domain: "test.local", JoinToken: "jt", ReaperInterval: -1, QueuePoll: time.Hour, OwnerCheck: time.Hour, MoveCheck: time.Hour,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_1", Hash: "h", CreatedAt: now}))
	post := func(path, token string, body any) *httptest.ResponseRecorder {
		b, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/"+path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		gw.Handler().ServeHTTP(rec, req)
		return rec
	}
	var node proto.RegisterNodeResponse
	rec := post("register", "jt", proto.RegisterNodeRequest{ID: "n1", URL: "http://127.0.0.1:1", Runtime: "local", Capacity: 1000})
	if err := json.Unmarshal(rec.Body.Bytes(), &node); err != nil || node.NodeToken == "" {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	for i := range proto.MaxNodeEvents {
		check(st.CreateSandbox(ctx, store.Sandbox{ID: fmt.Sprintf("sb_%03d", i), OwnerID: "o", TemplateID: "base", NodeID: "n1", Runtime: "local",
			State: proto.StateRunning, CreatedAt: now}))
	}
	return func(round string) {
		t.Helper()
		var evs []proto.NodeEvent
		for i := range proto.MaxNodeEvents {
			evs = append(evs, proto.NodeEvent{ID: fmt.Sprintf("evt_%s_%d", round, i), SandboxID: fmt.Sprintf("sb_%03d", i), Type: proto.EventSandboxPaused, At: time.Now()})
		}
		if rec := post("n1/events", node.NodeToken, proto.NodeEvents{Events: evs}); rec.Code != http.StatusNoContent {
			t.Fatalf("events: %d %s", rec.Code, rec.Body)
		}
	}
}

// A node that tells of 200 sandboxes at once gives up after 15 s and begins
// again. With a statement or more for each event it never ended when the
// database was 20 ms away.
func TestNodeEventsBudget(t *testing.T) {
	st, err := store.OpenSQLiteWith("sqlite-counting", filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	send := nodeOf200(t, st)
	for _, round := range []string{"a", "b"} {
		before := dbNow()
		send(round)
		got := dbNow().sub(before)
		t.Logf("%s: %+v", round, got)
		// The node, whether anybody listens (2), the sandboxes, and 7 for the stream.
		if got.statements > 11 || got.writes > 1 {
			t.Errorf("200 events cost %+v, more than 11 statements and 1 write", got)
		}
	}
	page, err := st.ListEvents(t.Context(), store.EventQuery{After: -1, Limit: 1000})
	if err != nil || len(page.Events) != 400 {
		t.Fatalf("%d events, %v", len(page.Events), err)
	}
	for i, ev := range page.Events {
		if want := fmt.Sprintf("evt_%s_%d", string("ab"[i/200]), i%200); ev.ID != want || ev.Cursor != int64(i+1) {
			t.Fatalf("event %d is %s with the cursor %d, want %s", i, ev.ID, ev.Cursor, want)
		}
	}
}

func TestDeliveriesBudget(t *testing.T) {
	st, err := store.OpenSQLiteWith("sqlite-counting", filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	var ds []store.Delivery
	for i := range 3 {
		w := store.Webhook{ID: fmt.Sprintf("wh_%d", i), OwnerID: "o", URL: "https://hooks.invalid/", CreatedAt: now, UpdatedAt: now}
		if err := st.CreateWebhook(t.Context(), w, 3); err != nil {
			t.Fatal(err)
		}
		for j := range 100 {
			ds = append(ds, store.Delivery{ID: fmt.Sprintf("dlv_%d_%d", i, j), WebhookID: w.ID, EventID: fmt.Sprintf("evt_%d", j), Payload: "{}", NextAttempt: now, CreatedAt: now})
		}
	}
	before := dbNow()
	if err := st.AddDeliveries(t.Context(), ds); err != nil {
		t.Fatal(err)
	}
	if got := dbNow().sub(before); got.statements > 4 || got.writes > 1 {
		t.Errorf("300 deliveries cost %+v, more than 4 statements and 1 write", got)
	}
}

// What a node tells holds the rows of many sandboxes. Whoever else changes many
// of them at once must take them in the same order, or Postgres ends one of the
// two with an error.
func TestPostgresNodeEventsDontDeadlock(t *testing.T) {
	st, err := store.OpenPostgres(postgresSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, now := t.Context(), time.Now().UTC()
	must := func(err error) {
		if err != nil {
			t.Error(err)
		}
	}
	must(st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_1", Hash: "h", CreatedAt: now}))
	must(st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", TokenHash: "h", LastHeartbeat: now, CreatedAt: now}))
	end := now.Add(time.Hour)
	const n = 200
	must(st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}))
	for i := n - 1; i >= 0; i-- { // the rows are in the table the other way around
		must(st.CreateSandbox(ctx, store.Sandbox{ID: fmt.Sprintf("sb_%03d", i), OwnerID: "o", TemplateID: "base", NodeID: "n1", Runtime: "local",
			State: proto.StateRunning, CreatedAt: now.Add(-time.Duration(i) * time.Second), ExpiresAt: &end, Uses: []store.SecretUse{{Name: "k"}}}))
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	during := func(what func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := what(); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	during(func() error {
		if _, err := st.SuspendOwner(ctx, "o", "x", time.Now()); err != nil {
			return fmt.Errorf("suspend: %w", err)
		}
		if _, err := st.ResumeOwner(ctx, "o", time.Now()); err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		return nil
	})
	during(func() error {
		if _, err := st.WriteSecret(ctx, store.Secret{OwnerID: "o", Name: "k", Value: "v"}, nil); err != nil {
			return fmt.Errorf("secret: %w", err)
		}
		return nil
	})
	for r := range 60 {
		var evs []store.Event
		for i := range n {
			evs = append(evs, store.Event{ID: fmt.Sprintf("evt_%d_%d", r, i), Type: "sandbox.paused", OwnerID: "o", SandboxID: fmt.Sprintf("sb_%03d", i), State: "paused", At: now, Data: "{}"})
		}
		if err := st.AddNodeEvents(ctx, "n1", evs); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
}

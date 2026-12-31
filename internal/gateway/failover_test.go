package gateway

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

// postgresFor returns the DSN of an empty schema on the test server.
func postgresFor(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(os.Getenv("SAFEPIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("SAFEPIT_TEST_POSTGRES_DSN must be a postgres:// URL")
	}
	if u.Host == "" {
		t.Skip("set SAFEPIT_TEST_POSTGRES_DSN to run this on Postgres")
	}
	admin, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("spgw_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// failoverNode is a node that knows what it runs.
type failoverNode struct {
	mu      sync.Mutex
	runs    map[string]bool
	created map[string]int
}

func (n *failoverNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/internal/v1/sandboxes"), "/")
	switch {
	case r.Method == http.MethodPost && id == "":
		var req proto.NodeCreateRequest
		json.NewDecoder(r.Body).Decode(&req)
		id = req.ID
		n.runs[id] = true
		n.created[id]++
	case r.Method == http.MethodDelete && n.runs[id]:
		delete(n.runs, id)
		w.WriteHeader(http.StatusNoContent)
		return
	case !n.runs[id]:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such sandbox"})
		return
	}
	writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning, Runtime: "local"})
}

// A database that fails over cuts every connection, refuses new ones for a
// while and is back with what was committed. The gateway goes on by itself, and
// what it told its clients is true.
func TestADatabaseFailover(t *testing.T) {
	ctx := t.Context()
	dsn := postgresFor(t)
	direct, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	db := storetest.NewPGProxy(t, dsn)
	db.SetRTT(time.Millisecond) // so that a cut finds work under way
	st, err := store.OpenPostgres(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := newTestServer(t, st, nil)
	now := time.Now().UTC()
	for _, err := range []error{
		st.CreateAdminToken(ctx, store.AdminToken{ID: "adm_1", Hash: "h", CreatedAt: now}), // events are kept
		st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready", Capacity: 100000, TokenHash: store.HashKey("tok"), LastHeartbeat: now.Add(time.Hour)}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	node := &failoverNode{runs: map[string]bool{}, created: map[string]int{}}
	ts := httptest.NewServer(node)
	defer ts.Close()
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))

	// Somebody follows the events meanwhile, on the same connections.
	var read []store.Event
	follow := func(until int64) {
		after := int64(-1)
		if len(read) > 0 {
			after = read[len(read)-1].Cursor
		}
		for {
			page, err := st.ListEvents(ctx, store.EventQuery{After: after, Limit: 100})
			if err != nil {
				if until < 0 {
					return
				}
				t.Fatal(err)
			}
			read = append(read, page.Events...)
			if len(page.Events) == 0 {
				return
			}
			after = page.Events[len(page.Events)-1].Cursor
		}
	}
	followed, stop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(followed)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				follow(-1)
			}
		}
	}()

	// Each client makes sandboxes and deletes every second one. After an error it
	// repeats the request: a create with its Idempotency-Key.
	var mu sync.Mutex
	alive, deleted := map[string]bool{}, map[string]bool{}
	var failed, served atomic.Int64
	var errs sync.Map
	call := func(method, path, key, body string) (int, string) {
		req := httptest.NewRequest(method, "http://api.test.local"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.keys["a"])
		if key != "" {
			req.Header.Set(proto.HeaderIdempotencyKey, key)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code >= 300 {
			failed.Add(1)
			n, _ := errs.LoadOrStore(method+" "+rec.Body.String(), new(atomic.Int64))
			n.(*atomic.Int64).Add(1)
		}
		return rec.Code, rec.Body.String()
	}
	quit := make(chan struct{})
	over := func() bool {
		select {
		case <-quit:
			return true
		default:
			return false
		}
	}
	var clients sync.WaitGroup
	for c := range 12 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			for i := 0; !over(); i++ {
				var sb proto.Sandbox
				for {
					code, body := call("POST", "/v1/sandboxes", fmt.Sprintf("%d-%d", c, i), `{"template":"base"}`)
					if code == http.StatusCreated {
						json.Unmarshal([]byte(body), &sb)
						break
					}
					if code < 500 && code != http.StatusConflict {
						t.Errorf("create: %d %s", code, body)
						return
					}
					if over() { // nobody was told of a sandbox
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				mu.Lock()
				if alive[sb.ID] || deleted[sb.ID] {
					t.Errorf("%s was given to two", sb.ID)
				}
				alive[sb.ID] = true
				mu.Unlock()
				served.Add(1)
				if i%2 == 1 {
					continue
				}
				for {
					code, body := call("DELETE", "/v1/sandboxes/"+sb.ID, "", "")
					if code == http.StatusNoContent || code == http.StatusNotFound {
						mu.Lock()
						delete(alive, sb.ID)
						deleted[sb.ID] = true
						mu.Unlock()
						break
					}
					if code < 500 && code != http.StatusConflict {
						t.Errorf("delete: %d %s", code, body)
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
		}()
	}

	works := func(why string) {
		t.Helper()
		n, end := served.Load(), time.Now().Add(20*time.Second)
		for served.Load() < n+24 {
			if time.Now().After(end) {
				errs.Range(func(k, v any) bool { t.Log(v.(*atomic.Int64).Load(), k); return true })
				t.Fatalf("%s: the gateway serves nobody", why)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	works("at first")
	for i := range 8 {
		db.Cut()
		works(fmt.Sprintf("cut %d", i+1))
	}
	for i, d := range []time.Duration{200 * time.Millisecond, 1500 * time.Millisecond} {
		db.Down()
		time.Sleep(d)
		db.Up()
		works(fmt.Sprintf("outage %d", i+1))
	}
	close(quit)
	clients.Wait()
	close(stop)
	<-followed
	if t.Failed() {
		return
	}
	if failed.Load() == 0 {
		t.Fatal("no request failed: the cuts found nothing under way")
	}
	// What could not be written meanwhile is written later, without anybody
	// asking for it: then only what clients were given is left, or what the
	// reaper is to remove.
	settled := time.Now().Add(20 * time.Second)
	for {
		list, err := direct.ListSandboxes(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		usage, err := direct.ListUsage(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		open := map[string]bool{}
		for id := range alive {
			open[id] = true
		}
		for id := range deleted {
			open[id] = true
		}
		for _, u := range usage {
			if u.Kind == "create" {
				delete(open, u.SandboxID)
			}
		}
		for _, sb := range list {
			if !alive[sb.ID] && sb.ExpiresAt == nil {
				open[sb.ID] = true
			}
		}
		if len(open) == 0 {
			break
		}
		if time.Now().After(settled) {
			t.Errorf("left without an end, or without the usage event of its start: %v", open)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.reapExpired(time.Now().Add(time.Second))
	follow(0)

	all, err := direct.ListEvents(ctx, store.EventQuery{After: -1, Limit: 1000000})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(read, all.Events, func(a, b store.Event) bool { return a.ID == b.ID && a.Cursor == b.Cursor }) {
		t.Errorf("who followed read %d events of %d", len(read), len(all.Events))
	}
	told := map[string]map[string]int{}
	for _, ev := range all.Events {
		if told[ev.SandboxID] == nil {
			told[ev.SandboxID] = map[string]int{}
		}
		told[ev.SandboxID][ev.Type]++
	}
	billed := map[string]map[string]int{}
	usage, err := direct.ListUsage(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range usage {
		if billed[u.SandboxID] == nil {
			billed[u.SandboxID] = map[string]int{}
		}
		billed[u.SandboxID][u.Kind]++
	}
	records := map[string]store.Sandbox{}
	list, err := direct.ListSandboxes(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, sb := range list {
		records[sb.ID] = sb
	}

	unbilled := 0
	for id := range alive {
		if sb := records[id]; sb.State != proto.StateRunning || !node.runs[id] {
			t.Errorf("%s was given to a client: state %q, on its node %v", id, sb.State, node.runs[id])
		}
	}
	for id := range deleted {
		if _, ok := records[id]; ok || node.runs[id] {
			t.Errorf("%s was deleted: recorded %v, on its node %v", id, ok, node.runs[id])
		}
		if n := told[id][proto.EventSandboxDeleted]; n != 1 {
			t.Errorf("%s was deleted: %d events about that", id, n)
		}
		if billed[id]["destroy"] == 0 {
			unbilled++
		}
	}
	for id, n := range told {
		for kind, n := range n {
			if n != 1 {
				t.Errorf("%s: %d events %s", id, n, kind)
			}
		}
		if (alive[id] || deleted[id]) && (n[proto.EventSandboxCreated] != 1 || n[proto.EventSandboxStarted] != 1) {
			t.Errorf("%s was given to a client: events %v", id, n)
		}
	}
	for id, n := range billed {
		for kind, n := range n {
			if n != 1 {
				t.Errorf("%s: %d usage events %s", id, n, kind)
			}
		}
	}
	for id, sb := range records {
		if !alive[id] {
			t.Errorf("%s is nobody's and still there: %s", id, sb.State)
		}
	}
	for id := range node.runs {
		if !alive[id] {
			t.Errorf("%s is nobody's and runs on its node", id)
		}
	}
	t.Logf("%d alive, %d deleted, %d requests failed, %d usage events of a delete missing", len(alive), len(deleted), failed.Load(), unbilled)
}

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// A request that can't be read changes nothing, whatever it was for.
func TestAPIRefusesWhatItCantRead(t *testing.T) {
	n, rt := newSaveNode(t, Config{})
	mustCreate(t, n, "sb1")
	mustSave(t, n, "sb1", "s", true)
	before := blobs(t, n, "")
	h := n.Handler()
	for _, route := range []string{
		"POST /internal/v1/sandboxes",
		"POST /internal/v1/sandboxes/restore",
		"POST /internal/v1/sandboxes/sb1/expire-idle",
		"POST /internal/v1/sandboxes/sb1/rebuild",
		"PATCH /internal/v1/sandboxes/sb1",
		"POST /internal/v1/sandboxes/sb1/snapshot",
		"POST /internal/v1/sandboxes/sb1/fork",
		"PUT /internal/v1/sandboxes/sb1/egress",
		"PUT /internal/v1/sandboxes/sb1/leases/l1",
		"POST /internal/v1/sandboxes/sb1/save",
		"POST /internal/v1/sandboxes/sb1/restore",
		"POST /internal/v1/sandboxes/sb1/forks",
		"POST /internal/v1/snapshots/s/sandboxes",
		"POST /internal/v1/snapshots/new/import",
	} {
		method, path, _ := strings.Cut(route, " ")
		for _, body := range []string{"", "{", `["a"]`} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
			var e proto.Error
			if err := json.Unmarshal(w.Body.Bytes(), &e); w.Code != http.StatusBadRequest || err != nil || e.Error == "" {
				t.Errorf("%s with %q: %d %s", route, body, w.Code, w.Body)
			}
		}
	}
	// A copy needs a name, and what is deleted a prefix.
	for _, r := range []*http.Request{
		httptest.NewRequest("POST", "/internal/v1/sandboxes/sb1/fork", strings.NewReader("{}")),
		httptest.NewRequest("POST", "/internal/v1/sandboxes/sb1/snapshot", strings.NewReader("{}")),
		httptest.NewRequest("DELETE", "/internal/v1/snapshots", nil),
	} {
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != http.StatusBadRequest {
			t.Errorf("%s %s: %d", r.Method, r.URL, w.Code)
		}
	}
	if got := rt.ids(); !slices.Equal(got, []string{"sb1"}) {
		t.Errorf("the runtime has %v", got)
	}
	if after := blobs(t, n, ""); !slices.Equal(before, after) {
		t.Errorf("the store had %v and has %v", before, after)
	}
}

func TestAPIOfASandboxThatIsNotThere(t *testing.T) {
	n, _ := newSaveNode(t, Config{})
	h := n.Handler()
	for _, c := range []struct{ route, body string }{
		{"GET /internal/v1/sandboxes/gone", ""},
		{"DELETE /internal/v1/sandboxes/gone", ""},
		{"POST /internal/v1/sandboxes/gone/pause", ""},
		{"POST /internal/v1/sandboxes/gone/resume", ""},
		{"POST /internal/v1/sandboxes/gone/wake-ahead", ""},
		{"POST /internal/v1/sandboxes/gone/expire-idle", `{"idle_sec":1}`},
		{"POST /internal/v1/sandboxes/gone/rebuild", "{}"},
		{"POST /internal/v1/sandboxes/gone/fork", `{"new_id":"f"}`},
		{"POST /internal/v1/sandboxes/gone/forks", `{"forks":[{"new_id":"f"},{"new_id":"g"}]}`},
		{"POST /internal/v1/sandboxes/gone/restore", `{"snapshot_id":"s"}`},
		{"PUT /internal/v1/sandboxes/gone/egress", "{}"},
	} {
		method, path, _ := strings.Cut(c.route, " ")
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(c.body))); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", c.route, w.Code, w.Body)
		}
	}
	if left := n.List(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestForkManyRefusals(t *testing.T) {
	ctx := t.Context()
	n, _ := newSaveNode(t, Config{})
	mustCreate(t, n, "sb1")
	many := make([]proto.NodeForkRequest, proto.MaxForks+1)
	for _, forks := range [][]proto.NodeForkRequest{nil, many} {
		if _, err := n.ForkMany(ctx, "sb1", forks); err == nil || !strings.Contains(err.Error(), "forks") {
			t.Errorf("%d forks: %v", len(forks), err)
		}
	}
	if l, err := n.ForkMany(ctx, "sb1", forkRequests("one")); err != nil || len(l) != 1 || l[0].ID != "one" {
		t.Errorf("one fork: %v, %v", l, err)
	}
	if _, err := n.ForkMany(ctx, "gone", forkRequests("x")); err == nil {
		t.Error("a fork of nothing")
	}
	// The second name is taken: the first copy doesn't stay either.
	if _, err := n.ForkMany(ctx, "sb1", forkRequests("two", "one")); err == nil {
		t.Error("a name was taken twice")
	}
	if _, err := n.Get("two"); err == nil {
		t.Error("a copy stayed although the other could not be made")
	}
	if state(t, n, "sb1") != proto.StateRunning {
		t.Error("the source doesn't run")
	}

	e, _ := n.get("sb1")
	e.state.set(proto.StateError)
	if _, err := n.ForkMany(ctx, "sb1", forkRequests("a", "b")); err == nil || !strings.Contains(err.Error(), "sandbox is error") {
		t.Errorf("fork of a sandbox that is being deleted: %v", err)
	}
	if _, err := n.RestoreInPlace(ctx, "sb1", "s"); err == nil || !strings.Contains(err.Error(), "sandbox is error") {
		t.Errorf("restore of a sandbox that is being deleted: %v", err)
	}
	e.state.set(proto.StateRunning)
}

func TestNamedSnapshotRefusals(t *testing.T) {
	ctx := t.Context()
	n, rt := newSaveNode(t, Config{})
	mustCreate(t, n, "sb1")
	mustSave(t, n, "sb1", "mine", false)
	for _, change := range []func(m *snapshot.Manifest){
		func(m *snapshot.Manifest) { m.Runtime = "other" },
		func(m *snapshot.Manifest) { m.CPUTemplate = "T2" },
	} {
		mustSave(t, n, "sb1", "theirs", false)
		m, err := snapshot.GetManifest(ctx, n.cfg.Snapshots, "snapshots/theirs/")
		if err != nil {
			t.Fatal(err)
		}
		change(m)
		if err := snapshot.PutManifest(ctx, n.cfg.Snapshots, "snapshots/theirs/", m); err != nil {
			t.Fatal(err)
		}
		var conflict conflictError
		if _, err := n.CreateFromSnapshot(ctx, "theirs", proto.NodeCreateRequest{ID: "sb2"}); !errors.As(err, &conflict) {
			t.Errorf("made of a snapshot of another kind of node: %v", err)
		}
		if _, err := n.RestoreInPlace(ctx, "sb1", "theirs"); !errors.As(err, &conflict) {
			t.Errorf("restored to a snapshot of another kind of node: %v", err)
		}
	}
	for _, id := range []string{"", "..", "../sandboxes", "a/b"} {
		if _, err := n.CreateFromSnapshot(ctx, id, proto.NodeCreateRequest{ID: "sb2"}); !errors.Is(err, errSnapshotID) {
			t.Errorf("a snapshot called %q: %v", id, err)
		}
		if _, err := n.ImportSnapshot(ctx, id, proto.NodeImportRequest{Image: "a.test/b"}); !errors.Is(err, errSnapshotID) {
			t.Errorf("an import called %q: %v", id, err)
		}
	}
	if _, err := n.CreateFromSnapshot(ctx, "mine", proto.NodeCreateRequest{}); err == nil {
		t.Error("a sandbox without an id")
	}
	if _, err := n.CreateFromSnapshot(ctx, "mine", proto.NodeCreateRequest{ID: "sb1"}); err == nil {
		t.Error("the id was taken")
	}
	auth := []proto.AuthBundle{{}}
	if _, err := n.CreateFromSnapshot(ctx, "mine", proto.NodeCreateRequest{ID: "sb2", Auth: auth}); !errors.Is(err, errSaveWithAuth) {
		t.Errorf("a session in a sandbox of a snapshot: %v", err)
	}
	if got := rt.ids(); !slices.Equal(got, []string{"sb1"}) {
		t.Errorf("the runtime has %v", got)
	}

	for _, mib := range []int{-1, 1<<20 + 1} {
		if _, err := n.ImportSnapshot(ctx, "img", proto.NodeImportRequest{Image: "a.test/b", DiskMiB: mib}); !errors.Is(err, errImageSize) {
			t.Errorf("an image of %d MiB: %v", mib, err)
		}
	}
	// Who waits for its turn to import may give up.
	var turns []*importTurn
	for range importPlaces {
		turn, err := n.imports.enter(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, turn)
	}
	gaveUp, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := n.ImportSnapshot(gaveUp, "img", proto.NodeImportRequest{Image: "a.test/b"}); !errors.Is(err, context.Canceled) {
		t.Errorf("an import that gave up: %v", err)
	}
	for _, turn := range turns {
		n.imports.leave(turn)
	}

	n.cfg.Snapshots = nil
	if _, err := n.CreateFromSnapshot(ctx, "mine", proto.NodeCreateRequest{ID: "sb2"}); !errors.Is(err, errNoStore) {
		t.Errorf("without a store: %v", err)
	}
	if _, err := n.ImportSnapshot(ctx, "img", proto.NodeImportRequest{Image: "a.test/b"}); !errors.Is(err, errNoStore) {
		t.Errorf("import without a store: %v", err)
	}
}

// A token that can't be saved leaves the one from before, and nothing beside it.
func TestNodeTokenThatCantBeSaved(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveNodeTokens(filepath.Join(file, "token"), "http://gw", "n1", "a", ""); err == nil {
		t.Error("saved below a file")
	}
	taken := filepath.Join(dir, "taken")
	if err := os.MkdirAll(filepath.Join(taken, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveNodeTokens(taken, "http://gw", "n1", "a", ""); err == nil {
		t.Error("saved over a directory")
	}
	if l, _ := os.ReadDir(dir); len(l) != 2 {
		t.Errorf("left beside the token: %v", l)
	}
	if err := saveNodeTokens("", "http://gw", "n1", "a", ""); err != nil {
		t.Errorf("a node that keeps no token: %v", err)
	}
}

// The node goes over to a new token only once it is on the disk: otherwise a
// restart would come back with one that the gateway no longer takes.
func TestRotatedTokenIsSavedFirst(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(proto.HeartbeatResponse{NodeToken: "new"})
	}))
	defer gw.Close()
	dir := t.TempDir()
	n := New(Config{ID: "n1", Runtime: newBindRuntime(t), TokenPath: filepath.Join(dir, "no", "token")})
	defer n.Close()
	n.rotateToken("old")
	if err := os.WriteFile(filepath.Join(dir, "no"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	jc := JoinConfig{GatewayURL: gw.URL}
	if _, err := n.heartbeatOnce(t.Context(), jc); err == nil || n.currentToken() != "old" {
		t.Fatalf("token %q, %v; want the old one and an error", n.currentToken(), err)
	}
	if err := os.Remove(filepath.Join(dir, "no")); err != nil {
		t.Fatal(err)
	}
	if _, err := n.heartbeatOnce(t.Context(), jc); err != nil || n.currentToken() != "new" {
		t.Fatalf("token %q, %v; want the new one", n.currentToken(), err)
	}
	if got, err := loadNodeToken(n.cfg.TokenPath, gw.URL, "n1"); err != nil || got != "new" {
		t.Errorf("on the disk: %q, %v", got, err)
	}
}

// An event is sent until the gateway has it, once each and in their order.
func TestEventsAreSentAgain(t *testing.T) {
	var mu sync.Mutex
	var got []string
	calls := 0
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var evs proto.NodeEvents
		_ = json.NewDecoder(r.Body).Decode(&evs)
		mu.Lock()
		defer mu.Unlock()
		if calls++; calls == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		for _, ev := range evs.Events {
			got = append(got, ev.ID)
		}
	}))
	defer gw.Close()
	n := New(Config{ID: "n1", Runtime: newBindRuntime(t)})
	defer n.Close()
	mustCreate(t, n, "sb1")
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	want, _ := n.events.next()
	if len(want) == 0 {
		t.Fatal("a pause makes no event")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); n.eventLoop(ctx, JoinConfig{GatewayURL: gw.URL}) }()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if left, _ := n.events.next(); len(left) == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the events are still waiting")
		}
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("the gateway has %v, want %d events", got, len(want))
	}
	for i, ev := range want {
		if got[i] != ev.ID {
			t.Errorf("event %d is %s, want %s", i, got[i], ev.ID)
		}
	}
}

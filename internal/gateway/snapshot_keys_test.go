package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// keyWorld is a gateway with two nodes that registered, and what it logged.
type keyWorld struct {
	t    *testing.T
	st   store.Store
	s    *Server
	url  string
	log  *syncBuffer
	toks map[string]string
}

func newKeyWorld(t *testing.T, secret string) *keyWorld {
	t.Helper()
	w := &keyWorld{t: t, st: store.NewMemory(), log: &syncBuffer{}, toks: map[string]string{}}
	w.serve(secret)
	w.register("a", "b")
	if err := w.st.UpsertTemplate(t.Context(), store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	for id, node := range map[string]string{"s-a": "a", "s-b": "b", "gone": "a"} {
		if err := w.st.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "o1", NodeID: node, TemplateID: "base", Runtime: "local", State: proto.StateRunning}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.st.DeleteSandbox(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *keyWorld) serve(secret string) {
	w.t.Helper()
	s, err := New(Config{Store: w.st, JoinToken: "join", PolicyKey: secret, ReaperInterval: time.Hour,
		Logger: slog.New(slog.NewTextHandler(w.log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		w.t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	w.t.Cleanup(func() { srv.Close(); s.Close() })
	w.s, w.url = s, srv.URL
}

func (w *keyWorld) register(ids ...string) {
	w.t.Helper()
	for _, id := range ids {
		req := proto.RegisterNodeRequest{ID: id, Runtime: "local", SnapshotsShared: true, Features: proto.NodeFeatures}
		code, body := w.post("/internal/v1/nodes/register", "join", req)
		var resp proto.RegisterNodeResponse
		if err := json.Unmarshal(body, &resp); err != nil || resp.NodeToken == "" {
			w.t.Fatalf("register: %d %s", code, body)
		}
		w.toks[id] = resp.NodeToken
	}
}

func (w *keyWorld) post(path, token string, in any) (int, []byte) {
	w.t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		w.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, w.url+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	if r, ok := in.(proto.RegisterNodeRequest); ok {
		req.Header.Set(proto.HeaderNodeToken, w.toks[r.ID])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// ask is what the node gets for the sandboxes.
func (w *keyWorld) ask(node string, ids ...string) (int, map[string]proto.SnapshotKey) {
	w.t.Helper()
	code, body := w.post("/internal/v1/nodes/"+node+"/snapshot-keys", w.toks[node], proto.SnapshotKeysRequest{Sandboxes: ids})
	var out proto.SnapshotKeys
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			w.t.Fatal(err)
		}
	}
	return code, out.Keys
}

// A node gets the keys of its own sandboxes and of those that move to it now, and
// no other ones.
func TestWhoGetsTheKeyOfASandbox(t *testing.T) {
	w := newKeyWorld(t, "cluster secret")
	ctx := t.Context()
	code, keys := w.ask("a", "s-a", "s-b", "gone", "nobody")
	if code != http.StatusOK || len(keys) != 1 || len(keys["s-a"]) != snapshot.KeySize {
		t.Fatalf("%d: %d keys", code, len(keys))
	}
	key := keys["s-a"]
	if _, again := w.ask("a", "s-a"); !bytes.Equal(again["s-a"], key) {
		t.Fatal("another key the second time")
	}
	if _, b := w.ask("b", "s-a"); len(b) != 0 {
		t.Fatal("the key went to a node that doesn't have the sandbox")
	}
	// Only while the move is under way.
	if err := w.st.BeginMove(ctx, "s-a", "m1", "a", "b"); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"a", "b"} {
		if _, got := w.ask(node, "s-a"); !bytes.Equal(got["s-a"], key) {
			t.Errorf("%s has no key during the move", node)
		}
	}
	if err := w.st.CancelMove(ctx, "s-a", "m1"); err != nil {
		t.Fatal(err)
	}
	if _, got := w.ask("b", "s-a"); len(got) != 0 {
		t.Error("b has the key after a move that was given up")
	}
	if err := w.st.BeginMove(ctx, "s-a", "m2", "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := w.st.FinishMove(ctx, "s-a", "m2"); err != nil {
		t.Fatal(err)
	}
	if _, got := w.ask("a", "s-a"); len(got) != 0 {
		t.Error("a has the key of a sandbox that left")
	}
	if _, got := w.ask("b", "s-a"); !bytes.Equal(got["s-a"], key) {
		t.Error("b has another key than the one that the snapshot is sealed with")
	}

	path := "/internal/v1/nodes/b/snapshot-keys"
	for name, token := range map[string]string{"no token": "", "another node's token": w.toks["a"], "the join token": "join"} {
		if code, body := w.post(path, token, proto.SnapshotKeysRequest{Sandboxes: []string{"s-b"}}); code != http.StatusNotFound || !strings.Contains(string(body), "register again") {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if code, _ := w.ask("a", make([]string, proto.MaxSnapshotKeys+1)...); code != http.StatusBadRequest {
		t.Errorf("too many: %d", code)
	}

	b64, _ := json.Marshal(key)
	log := w.log.take()
	if strings.Contains(log, string(key)) || strings.Contains(log, strings.Trim(string(b64), `"`)) {
		t.Error("the key is in the log")
	}
	kept, err := w.st.GetSnapshotKey(ctx, store.KeyOfSandbox, "s-a")
	if err != nil || strings.Contains(kept, strings.Trim(string(b64), `"`)) {
		t.Errorf("in the database: %q %v", kept, err)
	}
}

// Without its cluster secret, or with the row of another sandbox, a key can't be
// read. It is not replaced: what is sealed with it would be lost for good.
func TestKeyThatCannotBeDecrypted(t *testing.T) {
	w := newKeyWorld(t, "one")
	ctx := t.Context()
	_, keys := w.ask("a", "s-a")
	kept, err := w.st.GetSnapshotKey(ctx, store.KeyOfSandbox, "s-a")
	if err != nil {
		t.Fatal(err)
	}
	first := *w
	w.serve("two")
	w.register("a")
	if code, got := w.ask("a", "s-a"); code != http.StatusInternalServerError || len(got) != 0 {
		t.Fatalf("with another secret: %d, %d keys", code, len(got))
	}
	if now, err := w.st.GetSnapshotKey(ctx, store.KeyOfSandbox, "s-a"); err != nil || now != kept {
		t.Fatal("the key was replaced")
	}
	first.serve("one")
	first.register("a", "b")
	if _, got := first.ask("a", "s-a"); !bytes.Equal(got["s-a"], keys["s-a"]) {
		t.Fatal("the first secret doesn't open it any more")
	}
	if _, err := first.st.AddSnapshotKey(ctx, store.KeyOfSandbox, "s-b", kept); err != nil {
		t.Fatal(err)
	}
	if code, got := first.ask("b", "s-b"); code != http.StatusInternalServerError || len(got) != 0 {
		t.Fatalf("with the row of another sandbox: %d, %d keys", code, len(got))
	}
}

// A gateway without a cluster secret could not open tomorrow what is sealed today:
// it knows no keys.
func TestNoKeysWithoutAClusterSecret(t *testing.T) {
	w := newKeyWorld(t, "")
	code, body := w.post("/internal/v1/nodes/a/snapshot-keys", w.toks["a"], proto.SnapshotKeysRequest{Sandboxes: []string{"s-a"}})
	if code != http.StatusNotFound || !strings.Contains(string(body), "page not found") {
		t.Fatalf("%d %s", code, body)
	}
	if key := w.s.transferKey(store.Node{SnapshotsShared: true, Features: proto.NodeFeatureSealed}); key != nil {
		t.Error("a key for a fork")
	}
}

// Whether a snapshot is sealed goes by the nodes that write and read it.
func TestWhichNodesSeal(t *testing.T) {
	w := newKeyWorld(t, "secret")
	good := store.Node{ID: "n", SnapshotsShared: true, Features: proto.NodeFeatureSealed}
	old, alone, owned := good, good, good
	old.Features, alone.SnapshotsShared, owned.OwnerID = "", false, "o1"
	if w.s.transferKey(good, good) == nil {
		t.Error("no key between two nodes that can")
	}
	for name, n := range map[string]store.Node{"an old one": old, "one with its own disk": alone, "one of an owner": owned} {
		if w.s.transferKey(good, n) != nil {
			t.Errorf("a key with %s", name)
		}
	}
	if bytes.Equal(w.s.transferKey(good), w.s.transferKey(good)) {
		t.Error("two forks have the same key")
	}
	key := proto.SnapshotKey("k")
	sn := store.Snapshot{ID: "x", NodeID: "other", Shared: true, Runtime: "", Key: &key}
	if snapshotOn(sn, old) || !snapshotOn(sn, good) {
		t.Error("a sealed snapshot goes to a node that can't read it")
	}
	if sn.Key = nil; !snapshotOn(sn, old) {
		t.Error("a plain one goes to an old node as before")
	}
}

func TestOldSnapshotKeysGo(t *testing.T) {
	w := newKeyWorld(t, "secret")
	ctx := context.Background()
	w.ask("a", "s-a")
	if err := w.st.DeleteSandbox(ctx, "s-a"); err != nil {
		t.Fatal(err)
	}
	w.s.pruneSnapshotKeys(ctx, time.Now())
	if _, err := w.st.GetSnapshotKey(ctx, store.KeyOfSandbox, "s-a"); err != nil {
		t.Fatalf("at once: %v", err)
	}
	w.s.pruneSnapshotKeys(ctx, time.Now().Add(2*snapshotKeysKept))
	if _, err := w.st.GetSnapshotKey(ctx, store.KeyOfSandbox, "s-a"); err != store.ErrNotFound {
		t.Fatalf("later: %v", err)
	}
}

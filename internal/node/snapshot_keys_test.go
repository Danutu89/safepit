package node

import (
	"bytes"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/snapshot/snaptest"
	"github.com/Danutu89/safepit/internal/store"
)

// keyGateway is what a gateway knows of keys: whose each sandbox is. It has rows of
// sandboxes too, for how they sleep.
type keyGateway struct {
	*httptest.Server
	st *store.Memory

	mu    sync.Mutex
	owner map[string][]string // the nodes that may have the key of a sandbox
	keys  map[string]proto.SnapshotKey
	asked int
	// mode is "" or what is wrong with it: "old" or "away".
	mode string
	// cut are the nodes that can't reach it, and told counts reports by node.
	cut  map[string]bool
	told map[string]int
}

// broken answers what a gateway that is old or away does. Caller holds mu.
func (g *keyGateway) broken(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case g.mode == "old":
		http.NotFound(w, r)
	case g.mode == "away", g.cut[r.PathValue("id")]:
		http.Error(w, "away", http.StatusBadGateway)
	default:
		return false
	}
	return true
}

func newKeyGateway(t *testing.T) *keyGateway {
	g := &keyGateway{owner: map[string][]string{}, keys: map[string]proto.SnapshotKey{}, st: store.NewMemory(), cut: map[string]bool{}, told: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/nodes/{id}/snapshot-keys", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.asked++
		if g.broken(w, r) {
			return
		}
		var req proto.SnapshotKeysRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		out := proto.SnapshotKeys{Keys: map[string]proto.SnapshotKey{}}
		for _, id := range req.Sandboxes {
			if slices.Contains(g.owner[id], r.PathValue("id")) {
				if g.keys[id] == nil {
					g.keys[id] = bytes.Repeat([]byte{byte('A' + len(g.keys))}, snapshot.KeySize)
				}
				out.Keys[id] = g.keys[id]
			}
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /internal/v1/nodes/{id}/sleeps", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.broken(w, r) {
			return
		}
		var req proto.SleepsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		g.told[r.PathValue("id")]++
		out := proto.SleepsAnswer{Behind: map[string]int64{}}
		for id, said := range req.Sandboxes {
			is, at, err := g.st.SetSleep(r.Context(), r.PathValue("id"), id, said.Sleep, said.N)
			if err != nil {
				t.Error(err)
			}
			switch is {
			case store.SleepBehind:
				out.Behind[id] = at
			case store.SleepMoving:
				out.Moving = append(out.Moving, id)
			case store.SleepForeign:
				out.Foreign = append(out.Foreign, id)
			case store.SleepGone:
				out.Gone = append(out.Gone, id)
			}
		}
		writeJSON(w, http.StatusOK, out)
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func (g *keyGateway) set(mode string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mode = mode
}

func (g *keyGateway) give(id string, nodes ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.owner[id] = nodes
	ctx, sb := context.Background(), store.Sandbox{ID: id, OwnerID: "o", NodeID: nodes[0], State: proto.StateRunning}
	if cur, err := g.st.GetSandbox(ctx, id); err != nil {
		_ = g.st.CreateSandbox(ctx, sb)
	} else if cur.NodeID != nodes[0] {
		_ = g.st.BeginMove(ctx, id, "given", cur.NodeID, nodes[0])
		cur, _ = g.st.GetSandbox(ctx, id)
		_ = g.st.FinishMove(ctx, id, cur.MoveID)
	}
}

// bucketRuntime is keptRuntime whose snapshots have the guest's file "note" in the
// store that the node gives it.
type bucketRuntime struct{ *keptRuntime }

func (r bucketRuntime) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	if r.dead() {
		return nil, errors.New("its node was killed")
	}
	note, err := os.ReadFile(filepath.Join(r.root(id), "note"))
	if err != nil {
		return nil, err
	}
	key := prefix + "note"
	if _, err := store.Put(ctx, key, bytes.NewReader(note)); err != nil {
		return nil, err
	}
	m := &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Parts: map[string]string{"note": key}}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

func (r bucketRuntime) Hibernate(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return r.Snapshot(ctx, id, store, prefix)
}

func (r bucketRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	rc, err := store.Get(ctx, m.Part("note"))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var note bytes.Buffer
	if _, err := note.ReadFrom(rc); err != nil {
		return nil, err
	}
	in, err := r.keptRuntime.Restore(ctx, spec, store, m)
	if err == nil {
		err = os.WriteFile(filepath.Join(r.root(spec.ID), "note"), note.Bytes(), 0o600)
	}
	return in, err
}

func (r bucketRuntime) Wake(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	return r.Restore(ctx, spec, store, m)
}

// startSealed is startMover for a node with a bucket and a gateway.
func startSealed(t *testing.T, id, state string, m *keptMachine, b *snaptest.Bucket, g *keyGateway) keptNode {
	t.Helper()
	n := startMover(t, id, hostDisk{state, t.TempDir()}, m, func(cfg *Config, rt *keptRuntime) {
		rt.onSnapshot, rt.afterRestore = nil, nil
		cfg.Runtime, cfg.Snapshots = bucketRuntime{rt}, b.Open(t)
	})
	n.keys.link.Store(&JoinConfig{GatewayURL: g.URL})
	return n
}

// putToSleep hibernates a sandbox whatever its HibernateAfter is, and reports
// whether it did.
func putToSleep(t *testing.T, n keptNode, id string) bool {
	t.Helper()
	if _, err := n.Pause(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	e := n.entry(t, id)
	for end := time.Now().Add(5 * time.Second); e.open.Load() > 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	e.op.Lock()
	e.pausedAt = time.Now().Add(-2 * time.Hour)
	e.op.Unlock()
	n.keys.mu.Lock()
	n.keys.silent = time.Time{}
	n.keys.mu.Unlock()
	n.reap(t.Context())
	return e.state.get() == proto.StateHibernated
}

func noteIs(t *testing.T, n keptNode, id, want string) {
	t.Helper()
	if code, out := execOn(t, n, id, "cat $HOME/note"); code != http.StatusOK || out != want+"\n" {
		t.Fatalf("the note of %s on %s: %d %q, want %q\n%s", id, n.ID(), code, out, want, n.log)
	}
}

// A sandbox sleeps sealed and wakes with its files, also in the next process. No
// gateway is needed to fall asleep, once there is a key.
func TestSealedSleep(t *testing.T) {
	b, g, m, state := snaptest.New(t), newKeyGateway(t), newKeptMachine(t), t.TempDir()
	g.give("sb1", "n1")
	n := startSealed(t, "n1", state, m, b, g)
	createNoted(t, n, "sb1")
	if _, err := n.sandboxKey(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	g.set("away")
	if !putToSleep(t, n, "sb1") {
		t.Fatalf("it did not hibernate: %s", n.log)
	}
	if keys := b.Holding("kept"); len(keys) != 0 {
		t.Fatalf("the bucket has the file of the sandbox in %v", keys)
	}
	if m, err := snapshot.GetManifest(t.Context(), b.Open(t), hibernatePrefix("sb1")); !errors.Is(err, snapshot.ErrNeedsKey) {
		t.Fatalf("read without a key: %+v %v", m, err)
	}
	kept, err := os.ReadFile(n.keyPath("sb1"))
	if err != nil || bytes.Contains(kept, []byte("AAAA")) {
		t.Fatalf("the key on the disk: %q %v", kept, err)
	}
	if fi, _ := os.Stat(n.keyPath("sb1")); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}

	next := startSealed(t, "n1", n.killed(t), m, b, g)
	g.set("")
	if _, err := next.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, next, "sb1", "kept")
	if strings.Contains(next.log.String()+n.log.String(), "AAAA") {
		t.Error("the key is in the log")
	}
	if err := next.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(next.keyPath("sb1")); !os.IsNotExist(err) {
		t.Errorf("the key of a sandbox that is gone: %v", err)
	}
	if keys := b.Keys(""); len(keys) != 0 {
		t.Errorf("still in the bucket: %v", keys)
	}
}

// An older snapshot that somebody put back, or a plain one, does not wake the
// sandbox, which stays asleep and wakes once its own is there again.
func TestSealedSleepIsTheLastOne(t *testing.T) {
	b, g := snaptest.New(t), newKeyGateway(t)
	g.give("sb1", "n1")
	n := startSealed(t, "n1", t.TempDir(), newKeptMachine(t), b, g)
	createNoted(t, n, "sb1")
	putToSleep(t, n, "sb1")
	first := b.Copy()
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	execOn(t, n, "sb1", "echo newer > $HOME/note")
	putToSleep(t, n, "sb1")
	second := b.Copy()

	plain := b.Copy()
	plain[hibernatePrefix("sb1")+"note"] = []byte("planted\n")
	planted, _ := json.Marshal(snapshot.Manifest{Runtime: "bindfake", Parts: map[string]string{"note": hibernatePrefix("sb1") + "note"}})
	plain[hibernatePrefix("sb1")+"manifest.json"] = planted
	for name, objects := range map[string]map[string][]byte{"an older one": first, "a plain one": plain} {
		b.Restore(objects)
		if _, err := n.Resume(t.Context(), "sb1"); !errors.Is(err, snapshot.ErrNotSealed) {
			t.Fatalf("%s: %v", name, err)
		}
		if st := n.entry(t, "sb1").state.get(); st != proto.StateHibernated {
			t.Fatalf("%s: it is %s", name, st)
		}
	}
	b.Restore(second)
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, n, "sb1", "newer")
}

// With a gateway that knows no keys a node goes on as before, but one that has had
// a key writes nothing plain any more.
func TestKeysOfAnOlderGateway(t *testing.T) {
	b, g := snaptest.New(t), newKeyGateway(t)
	g.set("old")
	n := startSealed(t, "n1", t.TempDir(), newKeptMachine(t), b, g)
	createNoted(t, n, "sb1")
	if !putToSleep(t, n, "sb1") || len(b.Holding("kept")) == 0 {
		t.Fatalf("an old gateway: not asleep, or sealed; %s", n.log)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil { // a plain one still wakes
		t.Fatal(err)
	}
	noteIs(t, n, "sb1", "kept")

	// The gateway is upgraded: what is plain goes with the first sealed one.
	g.set("")
	g.give("sb1", "n1")
	if !putToSleep(t, n, "sb1") {
		t.Fatal(n.log)
	}
	if left := b.Holding("kept"); len(left) != 0 {
		t.Fatalf("plain and still there: %v", left)
	}

	// Another sandbox, and the gateway is an old one again, or away.
	createNoted(t, n, "sb2")
	for _, mode := range []string{"old", "away"} {
		g.set(mode)
		if putToSleep(t, n, "sb2") {
			t.Fatalf("it sleeps with a gateway that is %s: %v", mode, b.Holding("kept"))
		}
		if len(b.Keys("sandboxes/sb2/")) != 0 {
			t.Fatalf("written for a gateway that is %s: %v", mode, b.Keys("sandboxes/sb2/"))
		}
	}
	// Nor does the next process forget.
	if n.keys.had = false; !n.hadKeys() {
		t.Error("the next process would write plain")
	}
	if _, err := n.Resume(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, n, "sb2", "kept")
	g.set("")
	if putToSleep(t, n, "sb2") {
		t.Fatal("it sleeps though the gateway says that it is another node's")
	}
	g.give("sb2", "n1")
	if !putToSleep(t, n, "sb2") || len(b.Holding("kept")) != 0 {
		t.Fatalf("with a key: %s", n.log)
	}
}

// While a gateway does not answer, it is not asked for each sandbox at each tick.
func TestSilentGatewayIsLeftAlone(t *testing.T) {
	b, g := snaptest.New(t), newKeyGateway(t)
	g.set("away")
	n := startSealed(t, "n1", t.TempDir(), newKeptMachine(t), b, g)
	createNoted(t, n, "sb1")
	putToSleep(t, n, "sb1")
	for range 20 {
		n.reap(t.Context())
	}
	if g.asked != 1 {
		t.Errorf("asked %d times", g.asked)
	}
}

// A key that can't be read is an error, and stays for whoever repairs the disk.
func TestDamagedKeyIsNotReplaced(t *testing.T) {
	b, g, m := snaptest.New(t), newKeyGateway(t), newKeptMachine(t)
	g.give("sb1", "n1")
	g.give("sb2", "n1")
	n := startSealed(t, "n1", t.TempDir(), m, b, g)
	createNoted(t, n, "sb1")
	createNoted(t, n, "sb2")
	putToSleep(t, n, "sb1")
	putToSleep(t, n, "sb2")
	state := n.killed(t)
	// The key of another sandbox is one that can't be read.
	other, err := os.ReadFile(filepath.Join(state, keysDirName, "sb2"+keySuffix))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(state, keysDirName, "sb1"+keySuffix)
	if err := os.WriteFile(path, other, 0o600); err != nil {
		t.Fatal(err)
	}
	next := startSealed(t, "n1", state, m, b, g)
	if _, err := next.Resume(t.Context(), "sb1"); err == nil {
		t.Fatal("it woke with the key of another sandbox")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, other) {
		t.Error("the file was replaced")
	}
	if _, err := next.Resume(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
}

func sealedPair(t *testing.T) (movePair, *snaptest.Bucket, *keyGateway, *keptMachine) {
	b, g, there := snaptest.New(t), newKeyGateway(t), newKeptMachine(t)
	return movePair{startSealed(t, "n1", t.TempDir(), newKeptMachine(t), b, g), startSealed(t, "n2", t.TempDir(), there, b, g)}, b, g, there
}

// While a sandbox moves, both nodes may have its key; after it only the new one
// has it, and goes on without a gateway.
func TestSealedMove(t *testing.T) {
	p, b, g, there := sealedPair(t)
	g.give("sb1", "n1")
	createNoted(t, p.a, "sb1")
	o := p.offer(t, "sb1")
	var needs moveNeeds
	if err := json.Unmarshal(o.Needs, &needs); err != nil || needs.Format != snapshot.FormatSealed {
		t.Fatalf("a node that reads no sealed snapshots would take it: %+v %v", needs, err)
	}
	out := p.out(t, "sb1")
	if keys := b.Holding("kept"); len(keys) != 0 {
		t.Fatalf("plain: %v", keys)
	}
	// The row still names n1, and there is no move under way to n2.
	if _, code, body := moveStep[struct{}](t, p.b, "sb1", "in", arrival(out)); code == http.StatusOK {
		t.Fatalf("it arrived without a key: %s", body)
	}
	if held := heldIDs(t, p.b.Node); len(held) != 0 {
		t.Fatalf("n2 holds %v", held)
	}
	g.give("sb1", "n1", "n2")
	p.b.keys.silent = time.Time{}
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(out))
	g.give("sb1", "n2")
	g.set("away")
	if s := settle(t, p.b, "sb1", true); s.State != proto.StateRunning {
		t.Fatalf("settled: %+v\n%s", s, p.b.log)
	}
	settle(t, p.a, "sb1", false)
	usableOn(t, "sb1", p.b, p.a)

	if !putToSleep(t, p.b, "sb1") {
		t.Fatal(p.b.log)
	}
	next := startSealed(t, "n2", p.b.killed(t), there, b, g)
	g.set("")
	if _, err := next.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, next, "sb1", "kept")
}

// Without a key nothing leaves, and the sandbox goes on where it is.
func TestSealedMoveWithoutAGateway(t *testing.T) {
	p, b, g, _ := sealedPair(t)
	createNoted(t, p.a, "sb1")
	g.set("away")
	if _, code, body := moveStep[proto.MoveOffer](t, p.a, "sb1", "ask", proto.MoveAsk{MoveID: moveID}); code == http.StatusOK {
		t.Fatalf("offered: %s", body)
	}
	if _, code, body := moveStep[proto.MoveBundle](t, p.a, "sb1", "out", proto.MoveOut{MoveID: moveID, To: "n2", Key: moveKey}); code == http.StatusOK {
		t.Fatalf("given out: %s", body)
	}
	settle(t, p.a, "sb1", true)
	noteIs(t, p.a, "sb1", "kept")
	if left := b.Holding("kept"); len(left) != 0 {
		t.Fatalf("plain: %v", left)
	}
}

// crossFork sends a copy of sb1 on a to b, as the gateway does.
func crossFork(t *testing.T, p movePair, key proto.SnapshotKey, keep bool) error {
	t.Helper()
	snap, err := p.a.SnapshotForForkAs(t.Context(), "sb1", proto.NodeSnapshotRequest{NewID: "copy", Key: key})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.b.RestoreSnapshot(t.Context(), proto.NodeRestoreRequest{ID: "copy", ManifestPrefix: snap.ManifestPrefix, Key: key, KeepSnapshot: keep})
	return err
}

const forkOfCopy = "sandboxes/copy/fork/"

// A copy for another node is sealed with a key of its own, which only the two nodes
// have, and stays in the bucket as long as its memory still comes from there.
func TestSealedForkToAnotherNode(t *testing.T) {
	p, b, g, _ := sealedPair(t)
	g.give("sb1", "n1")
	g.give("copy", "n2")
	createNoted(t, p.a, "sb1")
	p.b.rt.memory = make(chan struct{})
	key := proto.SnapshotKey(strings.Repeat("T", snapshot.KeySize))
	if err := crossFork(t, p, key, false); err != nil {
		t.Fatal(err)
	}
	noteIs(t, p.b, "copy", "kept")
	if left := b.Holding("kept"); len(left) != 0 {
		t.Fatalf("plain: %v", left)
	}
	time.Sleep(20 * time.Millisecond)
	if len(b.Keys(forkOfCopy)) == 0 {
		t.Fatal("deleted while the memory of the copy still comes from it")
	}
	close(p.b.rt.memory)
	for end := time.Now().Add(5 * time.Second); len(b.Keys(forkOfCopy)) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still there: %v", b.Keys(forkOfCopy))
		}
	}
	for _, n := range []keptNode{p.a, p.b} {
		_ = filepath.WalkDir(n.disk.state, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if data, _ := os.ReadFile(path); bytes.Contains(data, key) {
					t.Errorf("%s has the key for the way", path)
				}
			}
			return nil
		})
	}
	// Its own sleep has its own key.
	if !putToSleep(t, p.b, "copy") {
		t.Fatal(p.b.log)
	}
	if _, err := p.b.Resume(t.Context(), "copy"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, p.b, "copy", "kept")
}

// A copy that is changed on its way, or comes plain when a key was given, does not
// start.
func TestSealedForkThatIsNot(t *testing.T) {
	p, b, g, _ := sealedPair(t)
	g.give("sb1", "n1")
	createNoted(t, p.a, "sb1")
	key := proto.SnapshotKey(strings.Repeat("T", snapshot.KeySize))
	if _, err := p.a.SnapshotForFork(t.Context(), "sb1", "copy"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.b.RestoreSnapshot(t.Context(), proto.NodeRestoreRequest{ID: "copy", ManifestPrefix: forkOfCopy, Key: key}); !errors.Is(err, snapshot.ErrNotSealed) {
		t.Fatalf("a plain one: %v", err)
	}
	if left := b.Keys(forkOfCopy); len(left) != 0 {
		t.Errorf("left after a failure: %v", left)
	}
}

// The node of the copy dies while the memory still comes from fork/. The copy is
// lost, as without keys, and what it leaves can be deleted without one.
func TestSealedForkOnANodeThatDies(t *testing.T) {
	p, b, g, there := sealedPair(t)
	g.give("sb1", "n1")
	createNoted(t, p.a, "sb1")
	p.b.rt.memory = make(chan struct{})
	if err := crossFork(t, p, proto.SnapshotKey(strings.Repeat("T", snapshot.KeySize)), false); err != nil {
		t.Fatal(err)
	}
	next := startSealed(t, "n2", p.b.killed(t), there, b, g)
	if held := heldIDs(t, next.Node); len(held) != 0 {
		t.Fatalf("the next process has %v, with half a memory", held)
	}
	if alive := there.alive(); len(alive) != 0 {
		t.Fatalf("still running: %v", alive)
	}
	if err := next.DeleteSnapshotPrefix(t.Context(), "sandboxes/copy/"); err != nil {
		t.Fatal(err)
	}
	if left := b.Keys("sandboxes/copy/"); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	noteIs(t, p.a, "sb1", "kept")
}

// A process that hands over waits for the memory, so the next one never needs the
// key for the way.
func TestSealedForkAndAHandover(t *testing.T) {
	p, _, g, _ := sealedPair(t)
	g.give("sb1", "n1")
	createNoted(t, p.a, "sb1")
	memory := make(chan struct{})
	p.b.rt.memory = memory
	if err := crossFork(t, p, proto.SnapshotKey(strings.Repeat("T", snapshot.KeySize)), false); err != nil {
		t.Fatal(err)
	}
	settled := make(chan error, 1)
	go func() { settled <- p.b.Settle(t.Context(), false) }()
	select {
	case err := <-settled:
		t.Fatalf("it settled with half a memory: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(memory)
	if err := <-settled; err != nil {
		t.Fatal(err)
	}
}

// The gateway deletes a snapshot that several copies start from as soon as all have
// started: none may still read from it, not even the one whose name it has.
func TestForkThatOthersStartFromIsReadWhole(t *testing.T) {
	p, b, g, _ := sealedPair(t)
	g.give("sb1", "n1")
	createNoted(t, p.a, "sb1")
	if err := crossFork(t, p, proto.SnapshotKey(strings.Repeat("T", snapshot.KeySize)), true); err != nil {
		t.Fatal(err)
	}
	if r := p.b.rt.restored; len(r) != 1 || r[0].OwnSnapshot {
		t.Fatalf("it reads on after it started: %+v", r)
	}
	if len(b.Keys(forkOfCopy)) == 0 {
		t.Fatal("the node deleted what others may need")
	}
}

// A fork on one node goes through the bucket when its own disk is too full, and
// that of a sandbox that sleeps reads its snapshot there.
func TestSealedForkOnOneNode(t *testing.T) {
	p, b, g, _ := sealedPair(t)
	g.give("sb1", "n1")
	createNoted(t, p.a, "sb1")
	p.a.forks = p.a.cfg.Snapshots
	var passed atomic.Int64 // deleted when the copy has started
	b.Before(func(method, key string) bool {
		if method == http.MethodDelete && strings.HasPrefix(key, "sandboxes/copy") {
			passed.Add(1)
			if bytes.Contains(b.Get(key), []byte("kept")) {
				t.Errorf("%s was plain", key)
			}
		}
		return true
	})
	if _, err := p.a.Fork(t.Context(), "sb1", "copy1"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, p.a, "copy1", "kept")
	one := passed.Load()
	if _, err := p.a.ForkMany(t.Context(), "sb1", []proto.NodeForkRequest{{NewID: "copy5"}, {NewID: "copy6"}}); err != nil {
		t.Fatal(err)
	}
	noteIs(t, p.a, "copy6", "kept")
	if one == 0 || passed.Load() == one {
		t.Fatal("they did not go through the bucket")
	}
	putToSleep(t, p.a, "sb1")
	if _, err := p.a.Fork(t.Context(), "sb1", "copy2"); err != nil {
		t.Fatal(err)
	}
	noteIs(t, p.a, "copy2", "kept")
	if _, err := p.a.ForkMany(t.Context(), "sb1", []proto.NodeForkRequest{{NewID: "copy3"}, {NewID: "copy4"}}); err != nil {
		t.Fatal(err)
	}
	noteIs(t, p.a, "copy4", "kept")
}

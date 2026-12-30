package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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

	"github.com/Danutu89/safepit/internal/oci/ocitest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// saveRuntime is hookRuntime with snapshots that have the file "f" of the guest,
// and that remember the size of their sandbox.
type saveRuntime struct {
	treeErr error // of SaveTree
	*hookRuntime
	mu     sync.Mutex
	stores []snapshot.SnapshotStore // of every Save
	onSave func(ctx context.Context, id, prefix string, opt runtime.SaveOptions) error
	size   int // DiskMiB of the manifests
}

func (r *saveRuntime) Save(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string, opt runtime.SaveOptions) (*snapshot.Manifest, error) {
	defer opt.Done()
	r.mu.Lock()
	r.stores = append(r.stores, store)
	r.mu.Unlock()
	b, _ := os.ReadFile(filepath.Join(r.root(id), "f"))
	if _, err := store.Put(ctx, prefix+"files", strings.NewReader(string(b))); err != nil {
		return nil, err
	}
	if r.onSave != nil {
		if err := r.onSave(ctx, id, prefix, opt); err != nil {
			return nil, err
		}
	}
	spec := r.spec(id)
	m := &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Template: spec.Template, RootOnly: opt.RootOnly, NoTemplate: spec.NoTemplate,
		VCPUs: spec.VCPUs, MemoryMiB: spec.MemoryMiB, DiskMiB: r.size, Parts: map[string]string{"files": prefix + "files"}}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

// Snapshot is that of a hibernation.
func (r *saveRuntime) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	b, _ := os.ReadFile(filepath.Join(r.root(id), "f"))
	if _, err := store.Put(ctx, prefix+"files", strings.NewReader(string(b))); err != nil {
		return nil, err
	}
	m := &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Parts: map[string]string{"files": prefix + "files"}}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

func (r *saveRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	rc, err := store.Get(ctx, m.Part("files"))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	in, err := r.hookRuntime.Restore(ctx, spec, store, m)
	if err != nil {
		return nil, err
	}
	return in, os.WriteFile(filepath.Join(r.root(spec.ID), "f"), b, 0o600)
}

func (r *saveRuntime) SaveTree(ctx context.Context, dir string, spec runtime.Spec, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	if r.treeErr != nil {
		return nil, r.treeErr
	}
	b, err := os.ReadFile(filepath.Join(dir, "f"))
	if err != nil {
		return nil, err
	}
	if _, err := store.Put(ctx, prefix+"files", strings.NewReader(string(b))); err != nil {
		return nil, err
	}
	m := &snapshot.Manifest{Runtime: r.Name(), Template: spec.Template, RootOnly: true, NoTemplate: true, Parts: map[string]string{"files": prefix + "files"}}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

func (r *saveRuntime) SnapshotFiles(_ context.Context, _ snapshot.SnapshotStore, _ *snapshot.Manifest, dir string, _ int) ([]proto.FileEntry, error) {
	switch dir {
	case "/":
		return []proto.FileEntry{{Name: "f"}}, nil
	case "/f":
		return nil, runtime.ErrNotDir
	case "/many":
		return nil, runtime.ErrTooManyFiles
	}
	return nil, os.ErrNotExist
}

func newSaveNode(t testing.TB, cfg Config) (*Node, *saveRuntime) {
	t.Helper()
	rt := &saveRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}}
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.ID, cfg.Runtime, cfg.Snapshots = "n1", rt, ctxStore{disk}
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	n := New(cfg)
	t.Cleanup(func() {
		rt.onDestroy = nil
		n.Close()
	})
	return n, rt
}

func (r *saveRuntime) write(t testing.TB, n *Node, id, text string) {
	t.Helper()
	e, ok := n.get(id)
	if !ok {
		t.Fatalf("no %s", id)
	}
	if err := os.WriteFile(filepath.Join(r.root(e.vm()), "f"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *saveRuntime) read(t testing.TB, n *Node, id string) string {
	t.Helper()
	e, ok := n.get(id)
	if !ok {
		t.Fatalf("no %s", id)
	}
	b, err := os.ReadFile(filepath.Join(r.root(e.vm()), "f"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// guestEnv is what a program in the sandbox sees.
func guestEnv(t testing.TB, n *Node, id, name string) string {
	t.Helper()
	e, ok := n.get(id)
	if !ok {
		t.Fatalf("no %s", id)
	}
	res, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Cmd: []string{"sh", "-c", `printf %s "$` + name + `"`}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Stdout
}

func mustSave(t testing.TB, n *Node, id, snap string, rootOnly bool) *proto.NodeSnapshot {
	t.Helper()
	s, err := n.SaveSnapshot(t.Context(), id, proto.NodeSaveRequest{SnapshotID: snap, RootOnly: rootOnly})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func state(t testing.TB, n *Node, id string) string {
	t.Helper()
	s, err := n.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return s.State
}

func TestSnapshotOutlivesItsSandbox(t *testing.T) {
	ctx := t.Context()
	n, rt := newSaveNode(t, Config{})
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Template: "py", VCPUs: 2, MemoryMiB: 700, Env: map[string]string{"SECRET": "old"}}); err != nil {
		t.Fatal(err)
	}
	rt.write(t, n, "sb1", "one")
	rt.onSave = func(ctx context.Context, id, _ string, opt runtime.SaveOptions) error {
		e := n.sbx[id]
		if e.op.TryLock() {
			t.Error("the sandbox can change while it is read")
			e.op.Unlock()
		}
		// While the files are sent nobody waits, and the sandbox may go.
		opt.Done()
		return n.Destroy(ctx, id)
	}
	got := mustSave(t, n, "sb1", "snapfull", false)
	want := proto.NodeSnapshot{Runtime: "bindfake", Template: "py", VCPUs: 2, MemoryMiB: 700, DiskMiB: 4096, SizeBytes: got.SizeBytes}
	if g, w := fmt.Sprintf("%+v", *got), fmt.Sprintf("%+v", want); g != w || got.SizeBytes == 0 {
		t.Errorf("got  %s\nwant %s", g, w)
	}
	rt.onSave = nil
	if l := blobs(t, n, "snapshots/"); len(l) != 2 {
		t.Fatalf("in the store: %v", l)
	}

	if _, err := n.CreateFromSnapshot(ctx, "snapfull", proto.NodeCreateRequest{ID: "sb2", Env: map[string]string{"NEW": "yes"}, VCPUs: 1, MemoryMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if s := rt.read(t, n, "sb2"); s != "one" {
		t.Errorf("the file has %q", s)
	}
	if s := rt.spec("sb2"); s.VCPUs != 2 || s.MemoryMiB != 700 || s.Template != "py" {
		t.Errorf("a sandbox with another's memory has to have its size: %+v", s)
	}
	if v, id, old := guestEnv(t, n, "sb2", "NEW"), guestEnv(t, n, "sb2", "SAFEPIT_SANDBOX_ID"), guestEnv(t, n, "sb2", "SECRET"); v != "yes" || id != "sb2" || old != "" {
		t.Errorf("environment: NEW=%q, id %q, of the source %q", v, id, old)
	}

	rt.size = 3000
	mustSave(t, n, "sb2", "snapfiles", true)
	if _, err := n.CreateFromSnapshot(ctx, "snapfiles", proto.NodeCreateRequest{ID: "sb3", VCPUs: 1, MemoryMiB: 256, DiskMiB: 1000}); err != nil {
		t.Fatal(err)
	}
	if s := rt.spec("sb3"); s.VCPUs != 1 || s.MemoryMiB != 256 || s.DiskMiB != 3000 {
		t.Errorf("files alone fit any size but a smaller disk: %+v", s)
	}
	if err := n.Destroy(ctx, "sb2"); err != nil {
		t.Fatal(err)
	}
	if l := blobs(t, n, "snapshots/"); len(l) != 4 {
		t.Errorf("a delete of the source took from its snapshots: %v", l)
	}
	if l := blobs(t, n, "sandboxes/"); len(l) != 0 {
		t.Errorf("left: %v", l)
	}
}

// A sandbox goes on as it was before its snapshot.
func TestSavePausedSandbox(t *testing.T) {
	n, _ := newSaveNode(t, Config{HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	mustSave(t, n, "sb1", "a", true)
	if s := state(t, n, "sb1"); s != proto.StateRunning {
		t.Errorf("a running one is %s", s)
	}
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	mustSave(t, n, "sb1", "b", true)
	if s := state(t, n, "sb1"); s != proto.StatePaused {
		t.Errorf("a paused one is %s", s)
	}
	hibernate(t, n, "sb1")
	mustSave(t, n, "sb1", "c", true)
	if s := state(t, n, "sb1"); s != proto.StatePaused {
		t.Errorf("a hibernated one is %s", s)
	}
}

func TestSaveRefusals(t *testing.T) {
	ctx := t.Context()
	n, rt := newSaveNode(t, Config{})
	mustCreate(t, n, "sb1")
	e := n.sbx["sb1"]
	for _, id := range []string{"", "../sandboxes/sb1", "a/b", "."} {
		if _, err := n.SaveSnapshot(ctx, "sb1", proto.NodeSaveRequest{SnapshotID: id}); !errors.Is(err, errSnapshotID) {
			t.Errorf("save as %q: %v", id, err)
		}
		if _, err := n.CreateFromSnapshot(ctx, id, proto.NodeCreateRequest{ID: "sb2"}); !errors.Is(err, errSnapshotID) {
			t.Errorf("create from %q: %v", id, err)
		}
	}
	var conflict conflictError
	if _, err := n.CreateFromSnapshot(ctx, "gone", proto.NodeCreateRequest{ID: "sb2"}); !errors.As(err, &conflict) {
		t.Errorf("create from nothing: %v", err)
	}

	e.auth = map[string]proto.AuthBundle{"codex": {Agent: "codex"}}
	if _, err := n.SaveSnapshot(ctx, "sb1", proto.NodeSaveRequest{SnapshotID: "a"}); !errors.Is(err, errSaveWithAuth) {
		t.Errorf("save with a session: %v", err)
	}
	if _, err := n.RestoreInPlace(ctx, "sb1", "a"); !errors.Is(err, errSaveWithAuth) {
		t.Errorf("restore with a session: %v", err)
	}
	e.auth = nil

	rt.onSave = func(context.Context, string, string, runtime.SaveOptions) error { return errors.New("no") }
	if _, err := n.SaveSnapshot(ctx, "sb1", proto.NodeSaveRequest{SnapshotID: "a"}); err == nil {
		t.Error("a save that failed did not")
	}
	rt.onSave = nil
	rt.room = func() runtime.Room { return runtime.Room{DiskBytes: 1 << 30, MemoryBytes: 1 << 40} }
	var pub publicError
	if _, err := n.SaveSnapshot(ctx, "sb1", proto.NodeSaveRequest{SnapshotID: "a"}); !errors.As(err, &pub) || !strings.Contains(err.Error(), "too full: a snapshot needs") {
		t.Errorf("save on a full disk: %v", err)
	}
	if l := blobs(t, n, ""); len(l) != 0 {
		t.Errorf("left in the store: %v", l)
	}
	if !e.op.TryLock() {
		t.Error("the sandbox is still locked")
	} else {
		e.op.Unlock()
	}
}

func TestRestoreInPlace(t *testing.T) {
	for _, before := range []string{proto.StateRunning, proto.StatePaused, proto.StateHibernated} {
		t.Run(before, func(t *testing.T) {
			ctx := t.Context()
			n, rt := newSaveNode(t, Config{HibernateAfter: time.Nanosecond, StateDir: t.TempDir()})
			if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Env: map[string]string{"K": "v"},
				Egress: &proto.EgressPolicy{AllowDomains: []string{"example.com"}}}); err != nil {
				t.Fatal(err)
			}
			rt.write(t, n, "sb1", "good")
			mustSave(t, n, "sb1", "snap", false)
			for i := range 3 { // the runtime ID changes to and fro
				rt.write(t, n, "sb1", "broken")
				switch before {
				case proto.StatePaused:
					if _, err := n.Pause(ctx, "sb1"); err != nil {
						t.Fatal(err)
					}
				case proto.StateHibernated:
					hibernate(t, n, "sb1")
				}
				s, err := n.RestoreInPlace(ctx, "sb1", "snap")
				if err != nil {
					t.Fatal(err)
				}
				if s.ID != "sb1" || s.State != proto.StateRunning {
					t.Errorf("%d: %+v", i, s)
				}
				if got := rt.read(t, n, "sb1"); got != "good" {
					t.Errorf("%d: the file has %q", i, got)
				}
				if ids := rt.ids(); len(ids) != 1 {
					t.Errorf("%d: in the runtime: %v", i, ids)
				}
				if v, id := guestEnv(t, n, "sb1", "K"), guestEnv(t, n, "sb1", "SAFEPIT_SANDBOX_ID"); v != "v" || id != "sb1" {
					t.Errorf("%d: environment: K=%q, id %q", i, v, id)
				}
				if e := n.sbx["sb1"]; e.recorded || e.manifest != nil || e.proxyLn == nil {
					t.Errorf("%d: recorded %v, manifest %v, proxy %v", i, e.recorded, e.manifest, e.proxyLn)
				}
				if l := blobs(t, n, "sandboxes/"); len(l) != 0 {
					t.Errorf("%d: what it was is still in the store: %v", i, l)
				}
			}
			hibernate(t, n, "sb1") // and its life goes on
			if err := n.Destroy(ctx, "sb1"); err != nil {
				t.Fatal(err)
			}
			if l := blobs(t, n, "snapshots/"); len(l) != 2 {
				t.Errorf("the snapshot after all this: %v", l)
			}
		})
	}
}

func TestRestoreInPlaceThatFailsLeavesTheOldOne(t *testing.T) {
	ctx := t.Context()
	for _, before := range []string{proto.StateRunning, proto.StateHibernated} {
		n, rt := newSaveNode(t, Config{HibernateAfter: time.Nanosecond, StateDir: t.TempDir()})
		mustCreate(t, n, "sb1")
		rt.write(t, n, "sb1", "old")
		mustSave(t, n, "sb1", "full", false)
		rt.size = 9000
		mustSave(t, n, "sb1", "big", true)
		if before == proto.StateHibernated {
			hibernate(t, n, "sb1")
		}
		var conflict conflictError
		if _, err := n.RestoreInPlace(ctx, "sb1", "big"); !errors.As(err, &conflict) {
			t.Errorf("a bigger disk: %v", err)
		}
		if _, err := n.RestoreInPlace(ctx, "sb1", "gone"); !errors.As(err, &conflict) {
			t.Errorf("no snapshot: %v", err)
		}
		n.sbx["sb1"].spec.MemoryMiB = 1024
		if _, err := n.RestoreInPlace(ctx, "sb1", "full"); !errors.As(err, &conflict) {
			t.Errorf("the memory of a smaller one: %v", err)
		}
		n.sbx["sb1"].spec.MemoryMiB = 0
		rt.onRestore = func(_ context.Context, id string) error {
			if id == "sb1" {
				return nil
			}
			return errors.New("no")
		}
		if _, err := n.RestoreInPlace(ctx, "sb1", "full"); err == nil {
			t.Error("a restore that failed did not")
		}
		if s := state(t, n, "sb1"); s != before {
			t.Errorf("%s before and %s after", before, s)
		}
		if _, err := n.Resume(ctx, "sb1"); err != nil {
			t.Fatal(err)
		}
		if s := rt.read(t, n, "sb1"); s != "old" {
			t.Errorf("the file has %q", s)
		}
		if ids := rt.ids(); !slices.Equal(ids, []string{"sb1"}) {
			t.Errorf("in the runtime: %v", ids)
		}
	}
}

func forkRequests(ids ...string) []proto.NodeForkRequest {
	var l []proto.NodeForkRequest
	for _, id := range ids {
		l = append(l, proto.NodeForkRequest{NewID: id})
	}
	return l
}

func TestForkMany(t *testing.T) {
	ctx := t.Context()
	n, rt := newSaveNode(t, Config{HibernateAfter: time.Nanosecond})
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Env: map[string]string{"K": "v"}}); err != nil {
		t.Fatal(err)
	}
	rt.write(t, n, "sb1", "text")
	ids := []string{"f1", "f2", "f3", "f4", "f5"}
	var mu sync.Mutex
	starting, most := 0, 0
	two := make(chan struct{})
	beside := sync.OnceFunc(func() { close(two) })
	rt.onRestore = func(ctx context.Context, id string) error {
		mu.Lock()
		starting++
		most = max(most, starting)
		if starting == 2 {
			beside()
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			defer mu.Unlock()
			starting--
		}()
		// The source is free again, and the copies start beside each other. One at
		// a time looks, or they would find the source held by another that looks.
		mu.Lock()
		free := n.sbx["sb1"].op.TryLock()
		if free {
			n.sbx["sb1"].op.Unlock()
		}
		mu.Unlock()
		if !free {
			return errors.New("the source is held")
		}
		select {
		case <-two:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("one after the other")
		}
	}
	reqs := forkRequests(ids...)
	reqs[1].Egress = &proto.EgressPolicy{AllowDomains: []string{"example.com"}}
	reqs[2].IdlePauseSec = 77
	got, err := n.ForkMany(ctx, "sb1", reqs)
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.stores) != 1 {
		t.Errorf("the source was copied %d times", len(rt.stores))
	}
	if most > forkParallel {
		t.Errorf("%d started at once", most)
	}
	for i, s := range got {
		if s.ID != ids[i] || s.State != proto.StateRunning || rt.read(t, n, s.ID) != "text" {
			t.Errorf("%+v", s)
		}
		if id, v := guestEnv(t, n, s.ID, "SAFEPIT_SANDBOX_ID"), guestEnv(t, n, s.ID, "K"); id != s.ID || v != "v" {
			t.Errorf("%s: id %q, K=%q", s.ID, id, v)
		}
	}
	if p := n.sbx["f2"].policy; p == nil || !slices.Equal(p.AllowDomains, []string{"example.com"}) {
		t.Errorf("policy: %+v", p)
	}
	if d := n.sbx["f3"].idle.IdlePauseSec; d != 77 {
		t.Errorf("idle pause: %d", d)
	}
	if l := blobs(t, n, ""); len(l) != 0 {
		t.Errorf("left in the store: %v", l)
	}

	// A hibernated source has its snapshot already.
	rt.onRestore = nil
	hibernate(t, n, "sb1")
	if _, err := n.ForkMany(ctx, "sb1", forkRequests("g1", "g2")); err != nil {
		t.Fatal(err)
	}
	if a, b := rt.read(t, n, "g1"), rt.read(t, n, "g2"); a != "text" || b != "text" {
		t.Errorf("the files have %q and %q", a, b)
	}
	if len(rt.stores) != 1 || state(t, n, "sb1") != proto.StateHibernated {
		t.Errorf("%d copies, the source is %s", len(rt.stores), state(t, n, "sb1"))
	}
	if n.Count() != 8 {
		t.Errorf("%d sandboxes", n.Count())
	}
}

// All of them or none, and none may leave anything.
func TestForkManyRollsBack(t *testing.T) {
	ctx := t.Context()
	n, rt := newSaveNode(t, Config{Capacity: 5, StateDir: t.TempDir()})
	mustCreate(t, n, "sb1")
	check := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: no error", what)
		}
		if ids := rt.ids(); !slices.Equal(ids, []string{"sb1"}) {
			t.Errorf("%s: in the runtime: %v", what, ids)
		}
		if n.Count() != 1 {
			t.Errorf("%s: %d sandboxes", what, n.Count())
		}
		if l := blobs(t, n, ""); len(l) != 0 {
			t.Errorf("%s: left in the store: %v", what, l)
		}
		if _, err := n.Resume(ctx, "sb1"); err != nil {
			t.Errorf("%s: the source: %v", what, err)
		}
	}
	_, err := n.ForkMany(ctx, "sb1", forkRequests("f1", "f2", "f3", "f4", "f5"))
	check("no room", err)
	if len(rt.stores) != 0 {
		t.Error("copied for forks that don't fit")
	}
	_, err = n.ForkMany(ctx, "sb1", forkRequests("f1", "f1"))
	check("the same id twice", err)
	rt.onSave = func(context.Context, string, string, runtime.SaveOptions) error { return errors.New("no") }
	_, err = n.ForkMany(ctx, "sb1", forkRequests("f1", "f2"))
	check("not copied", err)
	rt.onSave = nil
	bad := errors.New("the third")
	var ok atomic.Int32
	rt.onRestore = func(ctx context.Context, id string) error {
		if id != "f3" {
			ok.Add(1)
			return nil
		}
		for deadline := time.Now().Add(5 * time.Second); ok.Load() < 3 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return bad
	}
	if _, err = n.ForkMany(ctx, "sb1", forkRequests("f1", "f2", "f3", "f4")); !errors.Is(err, bad) {
		t.Errorf("one failed: %v", err)
	}
	check("one failed", err)
	left, cancel := context.WithCancel(ctx)
	rt.onRestore = func(context.Context, string) error { cancel(); return nil }
	_, err = n.ForkMany(left, "sb1", forkRequests("f1", "f2", "f3"))
	check("the client left", err)
	rt.onRestore = nil
	for _, k := range []int{0, proto.MaxForks + 1} {
		_, err = n.ForkMany(ctx, "sb1", make([]proto.NodeForkRequest, k))
		check(fmt.Sprint(k), err)
	}
	if _, err := n.ForkMany(ctx, "sb1", forkRequests("f1", "f2", "f3", "f4")); err != nil {
		t.Errorf("the places are not free: %v", err)
	}
}

// With a bucket, what stays on the node doesn't go through it.
func TestForksOnTheNodeSkipTheSharedStore(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	old := filepath.Join(dir, "work", "forks", "sandboxes", "x", "fork", "files")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n, rt := newSaveNode(t, Config{StateDir: dir, SnapshotsShared: true})
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the files of a process that died are still there: %v", err)
	}
	mustCreate(t, n, "sb1")
	if _, err := n.ForkMany(ctx, "sb1", forkRequests("f1", "f2")); err != nil {
		t.Fatal(err)
	}
	if len(rt.stores) != 1 || rt.stores[0] == n.cfg.Snapshots {
		t.Errorf("stores: %v", rt.stores)
	}
	if got := mustSave(t, n, "sb1", "s", true); !got.Shared || rt.stores[1] != n.cfg.Snapshots {
		t.Errorf("a named snapshot is for the other nodes too: %+v", got)
	}
}

func TestImportSnapshot(t *testing.T) {
	ctx := t.Context()
	n, rt := newSaveNode(t, Config{StateDir: t.TempDir(), EgressHostAccess: true, EgressAllowPrivate: true})
	ref := ocitest.Image(t, []string{"PATH=/app:/bin", "bad"}, map[string]string{"f": "of the image"})
	got, err := n.ImportSnapshot(ctx, "img", proto.NodeImportRequest{Image: ref, Template: "py"})
	if err != nil {
		t.Fatal(err)
	}
	if !got.RootOnly || got.Template != "py" || got.SizeBytes == 0 || !strings.HasPrefix(got.Digest, "sha256:") || !maps.Equal(got.Env, map[string]string{"PATH": "/app:/bin"}) {
		t.Errorf("%+v", got)
	}
	if left, _ := os.ReadDir(n.workDir); len(left) != 0 {
		t.Errorf("left on the disk: %v", left)
	}
	if _, err := n.CreateFromSnapshot(ctx, "img", proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if s := rt.read(t, n, "sb1"); s != "of the image" {
		t.Errorf("the file has %q", s)
	}
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); !errors.Is(err, errNoTemplate) {
		t.Errorf("a rebuild would replace the image: %v", err)
	}
	// Its copies and its snapshots are what it is.
	if _, err := n.ForkMany(ctx, "sb1", forkRequests("f1", "f2")); err != nil {
		t.Fatal(err)
	}
	mustSave(t, n, "f1", "again", false)
	if _, err := n.CreateFromSnapshot(ctx, "again", proto.NodeCreateRequest{ID: "sb2"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"f1", "f2", "sb2"} {
		if !rt.spec(id).NoTemplate {
			t.Errorf("%s would get the files of the template", id)
		}
	}

	var pub publicError
	if got, err := n.ImportSnapshot(ctx, "sized", proto.NodeImportRequest{Image: ref, Template: "py", DiskMiB: 9000}); err != nil || got.DiskMiB != 9000 {
		t.Errorf("with a disk of 9000 MiB: %+v, %v", got, err)
	}
	rt.treeErr = fmt.Errorf("mkfs: %w", runtime.ErrDiskTooSmall)
	if _, err := n.ImportSnapshot(ctx, "bad", proto.NodeImportRequest{Image: ref, DiskMiB: 200}); !errors.As(err, &pub) || !strings.Contains(err.Error(), "don't fit in 200 MiB") {
		t.Errorf("a disk that is too small: %v", err)
	}
	rt.treeErr = nil
	for _, bad := range []string{"UPPER", strings.TrimSuffix(ref, ":1") + ":2"} {
		if _, err := n.ImportSnapshot(ctx, "bad", proto.NodeImportRequest{Image: bad}); !errors.As(err, &pub) {
			t.Errorf("import of %q: %v", bad, err)
		}
	}
	if l := blobs(t, n, "snapshots/bad/"); len(l) != 0 {
		t.Errorf("left in the store: %v", l)
	}
}

// The name of a registry must not open what sandboxes can't reach.
func TestImportStaysOffTheNode(t *testing.T) {
	ref := ocitest.Image(t, nil, map[string]string{"f": "x"})
	for _, cfg := range []Config{{EgressAllowPrivate: true}, {EgressHostAccess: true}} {
		n, _ := newSaveNode(t, cfg)
		_, err := n.ImportSnapshot(t.Context(), "img", proto.NodeImportRequest{Image: ref})
		if pub := publicError(""); !errors.As(err, &pub) {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
}

func TestSnapshotAPI(t *testing.T) {
	n, _ := newSaveNode(t, Config{})
	mustCreate(t, n, "sb1")
	h := n.Handler()
	call := func(method, path, body string, code int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != code {
			t.Errorf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, code)
		}
		return rec.Body.String()
	}
	call("POST", "/internal/v1/sandboxes/sb1/save", `{"snapshot_id":"s","root_only":true}`, http.StatusOK)
	call("POST", "/internal/v1/sandboxes/gone/save", `{"snapshot_id":"t"}`, http.StatusNotFound)
	call("POST", "/internal/v1/snapshots/s/sandboxes", `{"id":"sb2"}`, http.StatusOK)
	call("POST", "/internal/v1/snapshots/gone/sandboxes", `{"id":"sb3"}`, http.StatusConflict)
	call("POST", "/internal/v1/sandboxes/sb1/restore", `{"snapshot_id":"s"}`, http.StatusOK)
	var l []proto.NodeSandbox
	if err := json.Unmarshal([]byte(call("POST", "/internal/v1/sandboxes/sb1/forks", `{"forks":[{"new_id":"f1"},{"new_id":"f2"}]}`, http.StatusOK)), &l); err != nil || len(l) != 2 {
		t.Errorf("forks: %v %v", l, err)
	}
	call("POST", "/internal/v1/snapshots/i/import", `{"image":"No"}`, http.StatusInternalServerError)
	if b := call("GET", "/internal/v1/snapshots/s/files", "", http.StatusOK); !strings.Contains(b, `"name":"f"`) {
		t.Errorf("files: %s", b)
	}
	call("GET", "/internal/v1/snapshots/s/files?path=/nothing", "", http.StatusNotFound)
	call("GET", "/internal/v1/snapshots/s/files?path=f", "", http.StatusBadRequest)
	call("GET", "/internal/v1/snapshots/s/files?path=/x/../many", "", http.StatusBadRequest)
	call("DELETE", "/internal/v1/snapshots?prefix=snapshots/s/", "", http.StatusNoContent)
	call("GET", "/internal/v1/snapshots/s/files", "", http.StatusConflict)
}

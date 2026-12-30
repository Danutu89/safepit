package node

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// farStore is a bucket that counts what goes to it and what comes from it.
type farStore struct {
	snapshot.SnapshotStore
	calls atomic.Int64
}

func (s *farStore) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	s.calls.Add(1)
	return s.SnapshotStore.Put(ctx, key, r)
}

func (s *farStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	s.calls.Add(1)
	return s.SnapshotStore.Get(ctx, key)
}

func (s *farStore) Delete(ctx context.Context, key string) error {
	s.calls.Add(1)
	return s.SnapshotStore.Delete(ctx, key)
}

func (s *farStore) List(ctx context.Context, prefix string) ([]snapshot.Info, error) {
	s.calls.Add(1)
	return s.SnapshotStore.List(ctx, prefix)
}

func (s *farStore) keys(t *testing.T, prefix string) []string {
	t.Helper()
	infos, err := s.SnapshotStore.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, in := range infos {
		out = append(out, in.Key)
	}
	return out
}

// newFarNode is a node with a bucket and a directory of its own. restoredFrom
// has the store that each restore read.
func newFarNode(t *testing.T) (n *Node, rt *storeRuntime, far *farStore, localFiles func() []string) {
	t.Helper()
	dir := t.TempDir()
	n, hooks := newHookNode(t, Config{StateDir: dir, SnapshotsShared: true, HibernateAfter: time.Nanosecond})
	far = &farStore{SnapshotStore: n.cfg.Snapshots}
	n.cfg.Snapshots = far
	rt = &storeRuntime{hookRuntime: hooks}
	n.cfg.Runtime = rt
	return n, rt, far, func() (files []string) {
		_ = filepath.WalkDir(filepath.Join(dir, "work", "forks"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
				files = append(files, p)
			}
			return nil
		})
		return files
	}
}

// storeRuntime reads the memory of what it restores, and remembers it.
type storeRuntime struct {
	*hookRuntime
	restored []string
}

func (r *storeRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	rc, err := store.Get(ctx, m.Parts["mem"])
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	r.restored = append(r.restored, string(b))
	return r.hookRuntime.Restore(ctx, spec, store, m)
}

// The copy of one fork on the same node does not go through the bucket either,
// and nothing of it stays on the disk, whether or not the fork starts.
func TestOneForkSkipsTheSharedStore(t *testing.T) {
	n, rt, far, localFiles := newFarNode(t)
	mustCreate(t, n, "sb1")
	if _, err := n.Fork(t.Context(), "sb1", "f1"); err != nil {
		t.Fatal(err)
	}
	if len(rt.restored) != 1 || rt.restored[0] != "mem of sb1" {
		t.Errorf("restored %q", rt.restored)
	}
	rt.onRestore = func(context.Context, string) error {
		if len(localFiles()) == 0 {
			t.Error("the copy is not on this node")
		}
		return errors.New("no")
	}
	if _, err := n.Fork(t.Context(), "sb1", "f2"); err == nil {
		t.Error("a fork that can't start did")
	}
	rt.onRestore = nil
	rt.onSnapshot = func(context.Context, string, string) error { return errors.New("no") }
	if _, err := n.Fork(t.Context(), "sb1", "f3"); err == nil {
		t.Error("a fork without a copy started")
	}
	if c := far.calls.Load(); c != 0 {
		t.Errorf("%d calls to the bucket, want none", c)
	}
	if l := localFiles(); len(l) != 0 {
		t.Errorf("left on the node: %v", l)
	}
}

// What must go through the bucket still does: a fork for another node, and one
// of a sandbox that sleeps there.
func TestForksThatNeedTheSharedStore(t *testing.T) {
	n, rt, far, localFiles := newFarNode(t)
	mustCreate(t, n, "sb1")
	res, err := n.SnapshotForFork(t.Context(), "sb1", "there")
	if err != nil {
		t.Fatal(err)
	}
	if got := far.keys(t, res.ManifestPrefix); len(got) != 2 {
		t.Errorf("for another node: %v", got)
	}
	if _, err := n.RestoreSnapshot(t.Context(), proto.NodeRestoreRequest{ID: "there", ManifestPrefix: res.ManifestPrefix}); err != nil {
		t.Error(err)
	}
	hibernate(t, n, "sb1")
	before := far.keys(t, "sandboxes/sb1/")
	if _, err := n.Fork(t.Context(), "sb1", "asleep"); err != nil {
		t.Fatal(err)
	}
	if after := far.keys(t, "sandboxes/sb1/"); len(after) == 0 || len(after) != len(before) {
		t.Errorf("the snapshot of the source was %v and is %v", before, after)
	}
	if s, err := n.Get("sb1"); err != nil || s.State != proto.StateHibernated {
		t.Errorf("the source: %+v, %v", s, err)
	}
	if len(rt.restored) != 2 || len(localFiles()) != 0 {
		t.Errorf("restored %q, on the node %v", rt.restored, localFiles())
	}
}

// On a disk that is almost full the copy goes to the bucket, as it always did.
func TestForkWithLittleDiskUsesTheSharedStore(t *testing.T) {
	n, rt, far, localFiles := newFarNode(t)
	mustCreate(t, n, "sb1")
	rt.room = func() runtime.Room { return runtime.Room{DiskBytes: spareDisk, MemoryBytes: 1 << 50} }
	rt.onRestore = func(context.Context, string) error {
		if l := localFiles(); len(l) != 0 {
			t.Errorf("on a full disk: %v", l)
		}
		return nil
	}
	if _, err := n.Fork(t.Context(), "sb1", "f1"); err != nil {
		t.Fatal(err)
	}
	if far.calls.Load() == 0 || len(rt.restored) != 1 {
		t.Errorf("%d calls to the bucket, restored %q", far.calls.Load(), rt.restored)
	}
	if got := far.keys(t, "sandboxes/f1/"); len(got) != 0 {
		t.Errorf("left in the bucket: %v", got)
	}
}

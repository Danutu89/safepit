//go:build linux

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// newRebuildNode has a runtime whose guests are directories of this machine:
// the files are copied for real, but no program is stopped.
func newRebuildNode(t *testing.T, cfg Config) (*Node, *bindRuntime) {
	t.Helper()
	rt := newBindRuntime(t)
	if cfg.Runtime == nil {
		cfg.Runtime = rt
	}
	n := New(cfg)
	n.stopScript = "true"
	n.packPrefix = `cd "$HOME" || exit 1; `
	t.Cleanup(func() { n.Close() })
	return n, rt
}

func (r *bindRuntime) root(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if g := r.guests[id]; g != nil {
		return filepath.Join(g.dir, "root")
	}
	return ""
}

func (r *bindRuntime) ids() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for id := range r.guests {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func put(t *testing.T, root, name, text string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func text(root, name string) string {
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		return "missing"
	}
	return string(b)
}

func awaitRebuild(t *testing.T, n *Node, id string) *proto.Rebuild {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s, err := n.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if s.Rebuild != nil && s.Rebuild.State != proto.RebuildRunning {
			return s.Rebuild
		}
	}
	t.Fatal("the rebuild does not end")
	return nil
}

func TestRebuildKeepsFilesIDAndSettings(t *testing.T) {
	n, rt := newRebuildNode(t, Config{})
	ctx := t.Context()
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Template: "x", Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	old := rt.root("sb1")
	big := strings.Repeat("0123456789abcdef", 200_000) // many events of the stream
	put(t, old, "home/dev/big", big, 0o600)
	put(t, old, "workspace/run.sh", "#!/bin/sh\n", 0o755)
	put(t, old, "opt/mine/f", "kept by request", 0o644)
	put(t, old, "usr/lib/old", "old system", 0o644)
	if err := os.Symlink("big", filepath.Join(old, "home/dev/link")); err != nil {
		t.Fatal(err)
	}

	// Twice: the runtime's IDs alternate.
	for i, vm := range []string{"sb1-b", "sb1"} {
		if _, err := n.Rebuild("sb1", proto.RebuildRequest{Keep: []string{"/opt/mine/"}}); err != nil {
			t.Fatal(err)
		}
		r := awaitRebuild(t, n, "sb1")
		if r.State != proto.RebuildDone || r.Error != "" || r.EndedAt == nil || r.CopiedBytes < int64(len(big)) {
			t.Fatalf("rebuild %d: %+v", i, r)
		}
		if got := rt.ids(); !slices.Equal(got, []string{vm}) {
			t.Fatalf("rebuild %d: the runtime has %v, want only %s", i, got, vm)
		}
		root := rt.root(vm)
		if text(root, "home/dev/big") != big || text(root, "opt/mine/f") != "kept by request" {
			t.Fatalf("rebuild %d: files did not come along", i)
		}
		if got := text(root, "usr/lib/old"); got != "missing" {
			t.Fatalf("rebuild %d: the old system came along: %q", i, got)
		}
		if l, err := os.Readlink(filepath.Join(root, "home/dev/link")); err != nil || l != "big" {
			t.Fatalf("rebuild %d: link %q, %v", i, l, err)
		}
		if st, err := os.Stat(filepath.Join(root, "workspace/run.sh")); err != nil || st.Mode().Perm() != 0o755 {
			t.Fatalf("rebuild %d: mode %v, %v", i, st, err)
		}
		// The node talks to the new one, which has the same name and settings.
		e, err := n.acquire(ctx, "sb1")
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: `echo "$SAFEPIT_SANDBOX_ID $A $HOME"`})
		if err != nil || strings.TrimSpace(res.Stdout) != "sb1 1 "+root {
			t.Fatalf("rebuild %d: %q, %v; want its own id, A=1 and %s", i, res.Stdout, err, root)
		}
		if spec := rt.specs[vm]; spec.Name != "sb1" || !spec.HoldStart {
			t.Fatalf("rebuild %d: created with %+v", i, spec)
		}
	}
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := rt.ids(); len(got) != 0 {
		t.Fatalf("left in the runtime: %v", got)
	}
}

// The services of the template start once, after the files are there.
func TestRebuildStartsServicesAfterTheFiles(t *testing.T) {
	n, rt := newRebuildNode(t, Config{})
	hook := "#!/bin/sh\n" + `cat "$HOME/home/dev/data" >> "$HOME/started" 2>&1; echo " $SAFEPIT_SANDBOX_ID" >> "$HOME/started"` + "\n"
	rt.prepare = func(root string) { put(t, root, "etc/safepit/start.d/10-x", hook, 0o755) }
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	put(t, rt.root("sb1"), "home/dev/data", "data", 0o644)
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	root, got := rt.root("sb1-b"), ""
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !strings.HasSuffix(got, "\n"); time.Sleep(5 * time.Millisecond) {
		got = text(root, "started")
	}
	if got != "data sb1\n" {
		t.Fatalf("the service saw %q", got)
	}
}

// roomOnce says that there is plenty of room, times times, and then none.
func roomOnce(times int) func() runtime.Room {
	return func() runtime.Room {
		if times--; times < 0 {
			return runtime.Room{MemoryBytes: 1 << 50}
		}
		return runtime.Room{DiskBytes: 1 << 50, MemoryBytes: 1 << 50}
	}
}

func TestRebuildThatFailsLeavesTheOldOne(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(n *Node, rt *bindRuntime)
		want   string
	}{
		"the image does not start": {func(_ *Node, rt *bindRuntime) {
			rt.createErr = &runtime.StartTimeoutError{Limit: time.Second}
		}, "did not start"},
		"no image": {func(_ *Node, rt *bindRuntime) {
			rt.createErr = &runtime.NoTemplateError{Name: "x"}
		}, "not installed"},
		"an old agent": {func(_ *Node, rt *bindRuntime) { rt.oldAgent = true }, "older than this server"},
		"a program that stays": {func(n *Node, _ *bindRuntime) {
			n.stopScript = "echo process 7 does not end >&2; exit 1"
		}, "process 7 does not end"},
		"files that can't be read": {func(n *Node, _ *bindRuntime) {
			n.packPrefix = "tar() { echo half; echo no disk >&2; return 2; }; "
		}, "no disk"},
		"files that can't be written": {func(_ *Node, rt *bindRuntime) {
			rt.prepare = func(root string) { put(t, root, "home/dev/data/x", "a directory in the way", 0o644) }
		}, "could not be written"},
		"a full disk": {func(_ *Node, rt *bindRuntime) {
			rt.room = func() runtime.Room { return runtime.Room{DiskBytes: spareDisk, MemoryBytes: 1 << 50} }
		}, "disk of the server is too full"},
		"an image that fills the disk": {func(_ *Node, rt *bindRuntime) {
			rt.room = roomOnce(2)
		}, "disk of the server is too full"},
		"files that fill the disk": {func(_ *Node, rt *bindRuntime) {
			rt.room = roomOnce(3)
		}, "disk of the server is too full"},
		"little memory": {func(_ *Node, rt *bindRuntime) {
			rt.room = func() runtime.Room { return runtime.Room{DiskBytes: 1 << 50, MemoryBytes: 1 << 20} }
		}, "too little free memory"},
	} {
		t.Run(name, func(t *testing.T) {
			n, rt := newRebuildNode(t, Config{})
			if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
				t.Fatal(err)
			}
			put(t, rt.root("sb1"), "home/dev/data", "data", 0o644)
			tc.breaks(n, rt)
			if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
				t.Fatal(err)
			}
			r := awaitRebuild(t, n, "sb1")
			if r.State != proto.RebuildFailed || !strings.Contains(r.Error, tc.want) || r.Step == "" {
				t.Fatalf("got %+v, want a failure with %q", r, tc.want)
			}
			if got := rt.ids(); !slices.Equal(got, []string{"sb1"}) {
				t.Fatalf("the runtime has %v, want only the old one", got)
			}
			e, err := n.acquire(t.Context(), "sb1")
			if err != nil {
				t.Fatal(err)
			}
			res, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: `cat "$HOME/home/dev/data"`})
			if err != nil || res.Stdout != "data" {
				t.Fatalf("the old one: %q, %v", res.Stdout, err)
			}
		})
	}
}

// Nothing to keep is no failure.
func TestRebuildWithoutFiles(t *testing.T) {
	n, rt := newRebuildNode(t, Config{})
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if got := rt.ids(); !slices.Equal(got, []string{"sb1-b"}) {
		t.Fatalf("the runtime has %v", got)
	}
}

// A call meanwhile is refused at once, and a delete ends the rebuild.
func TestDeleteDuringRebuild(t *testing.T) {
	n, rt := newRebuildNode(t, Config{})
	n.stopScript = "sleep 30"
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.acquire(t.Context(), "sb1"); !errors.Is(err, errRebuilding) {
		t.Fatalf("a call meanwhile: %v", err)
	}
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); !errors.Is(err, errRebuilding) {
		t.Fatalf("a second rebuild: %v", err)
	}
	for len(rt.ids()) < 2 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := rt.ids(); len(got) != 0 {
		t.Fatalf("left in the runtime: %v", got)
	}
}

// A sandbox under its other ID survives a restart of the node, hibernated.
func TestRebuiltSandboxHibernates(t *testing.T) {
	disk := newHostDisk(t)
	snaps, err := snapshot.NewDisk(disk.snaps)
	if err != nil {
		t.Fatal(err)
	}
	rt := &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}
	cfg := Config{Runtime: rt, Snapshots: snaps, StateDir: disk.state, HibernateAfter: time.Nanosecond}
	n, _ := newRebuildNode(t, cfg)
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	hibernate(t, n, "sb1")
	if got := rt.ids(); len(got) != 0 {
		t.Fatalf("hibernated, but the runtime has %v", got)
	}
	n.Close()
	n2 := New(cfg)
	defer n2.Close()
	if _, err := n2.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := rt.ids(); !slices.Equal(got, []string{"sb1-b"}) {
		t.Fatalf("the runtime has %v", got)
	}
}

func TestRebuildRefusals(t *testing.T) {
	n, _ := newRebuildNode(t, Config{})
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "home", "../x", "/", "/usr", "/usr/../sbin", "/proc/1", "/run/x", "/a\x00b"} {
		var bad *keepError
		if _, err := n.Rebuild("sb1", proto.RebuildRequest{Keep: []string{p}}); !errors.As(err, &bad) {
			t.Errorf("keep %q: %v", p, err)
		}
	}
	if _, err := n.Rebuild("sb2", proto.RebuildRequest{}); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("an unknown sandbox: %v", err)
	}
	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := New(Config{Runtime: rt})
	defer local.Close()
	if _, err := local.Rebuild("sb1", proto.RebuildRequest{}); !errors.Is(err, errNoRebuild) {
		t.Errorf("on the local runtime: %v", err)
	}
	got, err := cleanKeep([]string{"/home/dev/x", "/var/lib/postgresql/", "/homes"})
	if want := []string{"/etc/ssh/dev-ssh", "/home", "/homes", "/root", "/var/lib/postgresql", "/workspace"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("keep = %v, %v", got, err)
	}
}

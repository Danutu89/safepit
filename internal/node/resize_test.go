//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// resizeRuntime is a runtime whose guests have a disk, as far as the node
// can tell: StartFrom copies the directory of the old one.
type resizeRuntime struct {
	*hookRuntime
	growErr, startErr error

	dmu   sync.Mutex
	disks map[string]int // MiB
	grown []int64        // bytes that the guests were told of
	noWay bool           // the agent has no /v1/system/grow
}

func newResizeRuntime(t *testing.T) *resizeRuntime {
	rt := &resizeRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}, disks: map[string]int{}}
	rt.wrap = rt.guest
	return rt
}

func (r *resizeRuntime) disk(id string) int {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	return r.disks[id]
}

func (r *resizeRuntime) setDisk(id string, mib int) {
	r.dmu.Lock()
	defer r.dmu.Unlock()
	r.disks[id] = mib
}

func (r *resizeRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	in, err := r.hookRuntime.Create(ctx, spec)
	if err == nil {
		r.setDisk(spec.ID, spec.Size().DiskMiB)
	}
	return in, err
}

func (r *resizeRuntime) DiskMiB(id string) (int, error) { return r.disk(id), nil }

func (r *resizeRuntime) GrowDisk(_ context.Context, id string, mib int) error {
	if r.growErr != nil {
		return r.growErr
	}
	r.setDisk(id, mib)
	return nil
}

func (r *resizeRuntime) StartFrom(ctx context.Context, id string, spec runtime.Spec) (*runtime.Instance, error) {
	if r.startErr != nil {
		return nil, r.startErr
	}
	in, err := r.Create(ctx, spec)
	if err == nil {
		err = os.CopyFS(r.root(spec.ID), os.DirFS(r.root(id)))
	}
	return in, err
}

// guest answers what only the agent of a VM can do: it runs in front of the
// agent of the directory.
func (r *resizeRuntime) guest(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/system/grow" {
			h.ServeHTTP(w, req)
			return
		}
		r.dmu.Lock()
		defer r.dmu.Unlock()
		if r.noWay {
			http.NotFound(w, req)
			return
		}
		var g proto.GrowRequest
		_ = json.NewDecoder(req.Body).Decode(&g)
		r.grown = append(r.grown, g.DiskBytes)
		w.WriteHeader(http.StatusNoContent)
	})
}

// newResizeNode is a node with sandbox sb1, whose files take usedMiB.
func newResizeNode(t *testing.T, usedMiB int, cfg Config) (*Node, *resizeRuntime) {
	t.Helper()
	rt := newResizeRuntime(t)
	return newResizeNodeOn(t, usedMiB, cfg, rt), rt
}

func newResizeNodeOn(t *testing.T, usedMiB int, cfg Config, rt runtime.Runtime) *Node {
	t.Helper()
	bin := t.TempDir()
	df := "#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho /dev/root 9999999 " + strconv.Itoa(usedMiB<<10) + " 1 1% /\n"
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte(df), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cfg.Runtime = rt
	n, _ := newRebuildNode(t, cfg)
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", VCPUs: 1, MemoryMiB: 512}); err != nil {
		t.Fatal(err)
	}
	return n
}

func size(v, m, d int) proto.Size { return proto.Size{VCPUs: v, MemoryMiB: m, DiskMiB: d} }

func wantSize(t *testing.T, s *proto.NodeSandbox, now proto.Size, next *proto.Size) {
	t.Helper()
	if s.Size == nil || *s.Size != now {
		t.Fatalf("size %+v, want %+v", s.Size, now)
	}
	if (s.NextSize == nil) != (next == nil) || next != nil && *s.NextSize != *next {
		t.Fatalf("next size %+v, want %+v", s.NextSize, next)
	}
}

func TestMoreDiskIsThereAtOnce(t *testing.T) {
	n, rt := newResizeNode(t, 100, Config{})
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{DiskMiB: 8192})
	if err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, size(1, 512, 8192), nil)
	if rt.disk("sb1") != 8192 || !slices.Equal(rt.grown, []int64{8192 << 20}) || s.Rebuild != nil {
		t.Fatalf("disk %d, the guest was told %v, %+v", rt.disk("sb1"), rt.grown, s.Rebuild)
	}
	// Also for one that is paused: it wakes.
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if s, err = n.Resize(t.Context(), "sb1", proto.ResizeRequest{DiskMiB: 9000}); err != nil || s.State != proto.StateRunning {
		t.Fatalf("paused: %+v, %v", s, err)
	}
	wantSize(t, s, size(1, 512, 9000), nil)
}

// The image of a template may be bigger than the default: that is the size to
// grow from, and not one to cut.
func TestResizeStartsFromTheDiskThatIsThere(t *testing.T) {
	n, rt := newResizeNode(t, 100, Config{})
	rt.setDisk("sb1", 8192)
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{VCPUs: 1})
	if err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, size(1, 512, 8192), nil)
}

func TestAnOldAgentGetsItsDiskAtTheNextStart(t *testing.T) {
	n, rt := newResizeNode(t, 100, Config{})
	rt.noWay = true
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{DiskMiB: 8192})
	if err != nil {
		t.Fatal(err)
	}
	// The image has the size already: the next start only grows the filesystem.
	if s.NextSize == nil || s.NextSize.DiskMiB != 8192 {
		t.Fatalf("next size %+v", s.NextSize)
	}
}

func TestResizeWaitsForAStart(t *testing.T) {
	snaps, err := snapshot.NewDisk(t.TempDir()) // for the fork
	if err != nil {
		t.Fatal(err)
	}
	n, rt := newResizeNode(t, 100, Config{Snapshots: snaps})
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1024})
	if err != nil {
		t.Fatal(err)
	}
	next := size(1, 1024, runtime.Spec{}.Size().DiskMiB)
	wantSize(t, s, size(1, 512, next.DiskMiB), &next)
	// A second one adds to it.
	next.DiskMiB = 1024
	if s, err = n.Resize(t.Context(), "sb1", proto.ResizeRequest{DiskMiB: 1024}); err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, size(1, 512, 4096), &next)
	if got := rt.ids(); !slices.Equal(got, []string{"sb1"}) {
		t.Fatalf("something started: %v", got)
	}

	// A fork runs in the size of its source and waits for nothing.
	f, err := n.Fork(t.Context(), "sb1", "sb2")
	if err != nil {
		t.Fatal(err)
	}
	wantSize(t, f, size(1, 512, 4096), nil)

	// Back to what it has: nothing waits.
	if s, err = n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 512, DiskMiB: 4096}); err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, size(1, 512, 4096), nil)

	// A rebuild starts from a disk too.
	if _, err = n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 2048}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if s, err = n.Get("sb1"); err != nil {
		t.Fatal(err)
	}
	wantSize(t, s, size(1, 2048, 4096), nil)
}

func TestResizeWithARestartKeepsTheFiles(t *testing.T) {
	n, rt := newResizeNode(t, 100, Config{})
	put(t, rt.root("sb1"), "usr/lib/mine", "installed", 0o755)
	put(t, rt.root("sb1"), "home/dev/data", "data", 0o600)
	// Twice: the runtime's IDs alternate.
	for i, tc := range []struct {
		vm   string
		req  proto.ResizeRequest
		want proto.Size
	}{
		{"sb1-b", proto.ResizeRequest{MemoryMiB: 2048, DiskMiB: 8192, Restart: true}, size(1, 2048, 8192)},
		{"sb1", proto.ResizeRequest{DiskMiB: 1024, Restart: true}, size(1, 2048, 1024)},
	} {
		s, err := n.Resize(t.Context(), "sb1", tc.req)
		if err != nil {
			t.Fatal(err)
		}
		if s.Rebuild == nil || s.Rebuild.Kind != proto.RebuildResize {
			t.Fatalf("%d: no progress to follow: %+v", i, s.Rebuild)
		}
		if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone || r.Kind != proto.RebuildResize {
			t.Fatalf("%d: %+v", i, r)
		}
		if got := rt.ids(); !slices.Equal(got, []string{tc.vm}) {
			t.Fatalf("%d: the runtime has %v, want %s", i, got, tc.vm)
		}
		if got := rt.spec(tc.vm); got.Size() != tc.want || got.Next != nil || got.Name != "sb1" || !got.HoldStart {
			t.Fatalf("%d: started with %+v", i, got)
		}
		if s, err = n.Get("sb1"); err != nil || s.State != proto.StateRunning {
			t.Fatalf("%d: %+v, %v", i, s, err)
		}
		wantSize(t, s, tc.want, nil)
		if root := rt.root(tc.vm); text(root, "usr/lib/mine") != "installed" || text(root, "home/dev/data") != "data" {
			t.Fatalf("%d: files are missing", i)
		}
		e, err := n.acquire(t.Context(), "sb1")
		if err != nil {
			t.Fatal(err)
		}
		if res, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: `echo "$SAFEPIT_SANDBOX_ID"`}); err != nil || res.Stdout != "sb1\n" {
			t.Fatalf("%d: %q, %v", i, res.Stdout, err)
		}
	}
}

func TestResizeThatFailsLeavesTheOldOne(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks   func(n *Node, rt *resizeRuntime)
		want     string
		diskGoes bool // the smaller disk is forgotten, the memory still waits
	}{
		"it does not start": {func(_ *Node, rt *resizeRuntime) {
			rt.startErr = &runtime.StartTimeoutError{Limit: time.Second}
		}, "did not start", false},
		"the disk can't shrink": {func(_ *Node, rt *resizeRuntime) {
			rt.startErr = &runtime.ShrinkError{Why: "resize2fs: no"}
		}, "resize2fs: no", true},
		"a program that stays": {func(n *Node, _ *resizeRuntime) {
			n.stopScript = "echo process 7 does not end >&2; exit 1"
		}, "process 7 does not end", false},
		"an old agent": {func(_ *Node, rt *resizeRuntime) { rt.oldAgent = true }, "older than this server", false},
		"little memory": {func(_ *Node, rt *resizeRuntime) {
			rt.room = func() runtime.Room { return runtime.Room{DiskBytes: 1 << 50, MemoryBytes: 1 << 20} }
		}, "too little free memory", false},
	} {
		t.Run(name, func(t *testing.T) {
			n, rt := newResizeNode(t, 100, Config{})
			put(t, rt.root("sb1"), "home/dev/data", "data", 0o600)
			tc.breaks(n, rt)
			if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1024, DiskMiB: 2048, Restart: true}); err != nil {
				t.Fatal(err)
			}
			if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildFailed || !strings.Contains(r.Error, tc.want) {
				t.Fatalf("got %+v, want a failure with %q", r, tc.want)
			}
			if got := rt.ids(); !slices.Equal(got, []string{"sb1"}) || text(rt.root("sb1"), "home/dev/data") != "data" {
				t.Fatalf("the runtime has %v", got)
			}
			s, err := n.Get("sb1")
			if err != nil || s.State != proto.StateRunning {
				t.Fatalf("%+v, %v", s, err)
			}
			next := size(1, 1024, 2048)
			if tc.diskGoes {
				next.DiskMiB = 4096
			}
			wantSize(t, s, size(1, 512, 4096), &next)
			if _, err := n.acquire(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestADiskTooSmallForTheFiles(t *testing.T) {
	n, _ := newResizeNode(t, 1000, Config{})
	for _, restart := range []bool{false, true} {
		_, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{DiskMiB: 1355, Restart: restart})
		var pub publicError
		if !errors.As(err, &pub) || !strings.Contains(err.Error(), "take 1000 MiB") || !strings.Contains(err.Error(), "less than 1356 MiB") {
			t.Fatalf("restart %v: %v", restart, err)
		}
	}
	s, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{DiskMiB: 1356})
	if err != nil {
		t.Fatal(err)
	}
	next := size(1, 512, 1356)
	wantSize(t, s, size(1, 512, 4096), &next)
}

// What the server doesn't have can't be asked for, and what is there already may stay.
func TestResizeWithinTheServer(t *testing.T) {
	n, rt := newResizeNode(t, 100, Config{})
	rt.room = func() runtime.Room {
		return runtime.Room{DiskBytes: 1 << 50, MemoryBytes: 1 << 50, TotalMemory: 2 << 30, TotalDisk: 10 << 30}
	}
	for want, req := range map[string]proto.ResizeRequest{
		"has 2048 MiB of memory": {MemoryMiB: 2049},
		"has 10240 MiB":          {DiskMiB: 10241},
		"CPUs":                   {VCPUs: goruntime.NumCPU() + 1},
		"vcpus must be":          {VCPUs: -1},
	} {
		var se *sizeError
		if _, err := n.Resize(t.Context(), "sb1", req); !errors.As(err, &se) || !strings.Contains(err.Error(), want) {
			if goruntime.NumCPU() >= proto.MaxVCPUs && want == "CPUs" {
				continue // the limit of the API comes first
			}
			t.Errorf("%+v: %v, want %q", req, err, want)
		}
	}
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 2048, DiskMiB: 10240}); err != nil {
		t.Errorf("all that there is: %v", err)
	}
}

func TestResizeOverHTTP(t *testing.T) {
	n, _ := newResizeNode(t, 100, Config{})
	call := func(n *Node, id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PATCH", "/internal/v1/sandboxes/"+id, strings.NewReader(body))
		rec := httptest.NewRecorder()
		n.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := call(n, "sb1", `{"memory_mib":1024}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"next_size":{"vcpus":1,"memory_mib":1024,`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for id, tc := range map[string]struct {
		body string
		want int
	}{"sb1": {`{"vcpus":99}`, http.StatusBadRequest}, "sb9": {`{"vcpus":1}`, http.StatusNotFound}} {
		if rec := call(n, id, tc.body); rec.Code != tc.want {
			t.Errorf("%s %s: %d %s, want %d", id, tc.body, rec.Code, rec.Body, tc.want)
		}
	}
	// Containers and processes of the host have no size of their own.
	other, _ := newRebuildNode(t, Config{})
	if _, err := other.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	if rec := call(other, "sb1", `{"memory_mib":1024}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "only the firecracker runtime") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if s, err := other.Get("sb1"); err != nil || s.Size != nil {
		t.Fatalf("a size that nobody keeps: %+v, %v", s.Size, err)
	}
}

// What waits for the next start outlives the process of the node.
func TestResizeOutlivesTheNode(t *testing.T) {
	disk := newHostDisk(t)
	snaps, err := snapshot.NewDisk(disk.snaps)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Snapshots: snaps, StateDir: disk.state, HibernateAfter: time.Nanosecond}
	n, _ := newResizeNode(t, 100, cfg)
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1024, DiskMiB: 5000}); err != nil {
		t.Fatal(err)
	}
	hibernate(t, n, "sb1")
	n.Close()
	rt := newResizeRuntime(t)
	rt.setDisk("sb1", 5000)
	cfg.Runtime = rt
	again, _ := newRebuildNode(t, cfg)
	s, err := again.Get("sb1")
	if err != nil {
		t.Fatal(err)
	}
	next := size(1, 1024, 5000)
	wantSize(t, s, size(1, 512, 5000), &next)
	// While it is hibernated, the record changes too.
	if _, err := again.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 768}); err != nil {
		t.Fatal(err)
	}
	again.Close()
	third, _ := newRebuildNode(t, cfg)
	if s, err = third.Get("sb1"); err != nil {
		t.Fatal(err)
	}
	next.MemoryMiB = 768
	wantSize(t, s, size(1, 512, 5000), &next)
}

var _ runtime.Resizer = (*resizeRuntime)(nil)

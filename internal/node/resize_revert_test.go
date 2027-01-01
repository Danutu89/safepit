//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// revertRuntime is a liveRuntime whose sandboxes take CPU time as the test says,
// and whose guests say what they do.
type revertRuntime struct {
	*liveRuntime
	cpu               atomic.Int64 // time.Duration
	inFlight, usedMiB atomic.Int64
	old, silent       atomic.Bool // the agent doesn't say what it uses, or nothing
}

func (r *revertRuntime) CPUUsed(string) (time.Duration, error) {
	return time.Duration(r.cpu.Load()), nil
}
func (r *revertRuntime) LimitCPU(string, float64) error { return nil }

func (r *revertRuntime) status(h http.Handler) http.Handler {
	h = r.guest(h)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/status" {
			h.ServeHTTP(w, req)
			return
		}
		if r.silent.Load() {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		st := proto.GuestStatus{InFlight: int(r.inFlight.Load()), StartHooks: proto.StartHooksPending}
		if !r.old.Load() {
			st.MemoryMiB, st.MemoryUsedMiB = 2048, int(r.usedMiB.Load())
		}
		_ = json.NewEncoder(w).Encode(st)
	})
}

func newRevertNode(t *testing.T, cfg Config) (*Node, *revertRuntime) {
	t.Helper()
	rt := &revertRuntime{liveRuntime: &liveRuntime{resizeRuntime: newResizeRuntime(t)}}
	rt.wrap = rt.status
	return newResizeNodeOn(t, 100, cfg, rt), rt
}

// watched is a sandbox whose reaper looks at it when the test says so.
type watched struct {
	t   *testing.T
	n   *Node
	rt  *revertRuntime
	now time.Time
}

func (w *watched) entry(do func(e *entry)) {
	w.t.Helper()
	e, err := w.n.lock("sb1")
	if err != nil {
		w.t.Fatal(err)
	}
	defer e.op.Unlock()
	do(e)
}

// pass lets this long go by, with this share of a CPU used all the time.
func (w *watched) pass(d time.Duration, cpus float64) *proto.NodeSandbox {
	w.t.Helper()
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(revertLook)
		w.rt.cpu.Add(int64(cpus * float64(revertLook)))
		w.entry(func(e *entry) { w.n.tendRevert(w.t.Context(), e, w.now) })
	}
	s, err := w.n.Get("sb1")
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *watched) resize(req proto.ResizeRequest) *proto.NodeSandbox {
	w.t.Helper()
	s, err := w.n.Resize(w.t.Context(), "sb1", req)
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *watched) wants(s *proto.NodeSandbox, size proto.Size, waits string) {
	w.t.Helper()
	wantSize(w.t, s, size, nil)
	switch {
	case waits == "never" && s.SizeRevert != nil:
		w.t.Fatalf("it still gets %+v back", s.SizeRevert)
	case waits != "never" && (s.SizeRevert == nil || s.SizeRevert.WaitsFor != waits || s.SizeRevert.MemoryMiB != 512 || s.SizeRevert.VCPUs != 1):
		w.t.Fatalf("it gets %+v back, want 1 vCPU and 512 MiB, and that it waits for %q", s.SizeRevert, waits)
	}
}

// larger is a sandbox with 1 vCPU and 512 MiB that has 2 GiB for 10 minutes.
func larger(t *testing.T, cfg Config) *watched {
	t.Helper()
	n, rt := newRevertNode(t, cfg)
	w := &watched{t, n, rt, time.Now()}
	w.wants(w.resize(proto.ResizeRequest{MemoryMiB: 2048, DiskMiB: 8192, RevertAfterSec: 600}), size(1, 2048, 8192), "")
	rt.took()
	return w
}

func resized(t *testing.T, n *Node) (sizes []proto.Size, why []string) {
	t.Helper()
	n.events.mu.Lock()
	defer n.events.mu.Unlock()
	for _, ev := range n.events.waiting {
		if ev.Type == proto.EventSandboxResized {
			sizes, why = append(sizes, *ev.Size), append(why, ev.Reason)
		}
	}
	return sizes, why
}

func TestASizeForAWhile(t *testing.T) {
	w := larger(t, Config{})
	big, own := size(1, 2048, 8192), size(1, 512, 8192)
	w.wants(w.pass(10*time.Minute-revertLook, 0), big, "")
	// It is time, but it has to be quiet for a minute first.
	w.wants(w.pass(revertQuiet, 0), big, "")
	w.wants(w.pass(2*revertLook, 0), own, "never")
	if did := w.rt.took(); !slices.Equal(did, []string{"sb1 memory 512"}) {
		t.Fatalf("did %q", did)
	}
	if got := w.rt.ids(); !slices.Equal(got, []string{"sb1"}) {
		t.Fatalf("something started: %v", got)
	}
	sizes, why := resized(t, w.n)
	if !slices.Equal(sizes, []proto.Size{big, own}) || !slices.Equal(why, []string{proto.ResizedRequest, proto.ResizedRevert}) {
		t.Fatalf("the gateway heard %v, %v", sizes, why)
	}
}

func TestASizeForAWhileWaits(t *testing.T) {
	big, own := size(1, 2048, 8192), size(1, 512, 8192)
	for name, tc := range map[string]struct {
		cpus  float64
		busy  func(*revertRuntime)
		quiet func(*revertRuntime)
		waits string
	}{
		"for a build":              {cpus: 0.3, waits: proto.RevertWaitsCPU},
		"for a command":            {busy: func(r *revertRuntime) { r.inFlight.Store(1) }, quiet: func(r *revertRuntime) { r.inFlight.Store(0) }, waits: proto.RevertWaitsCommand},
		"for its memory":           {busy: func(r *revertRuntime) { r.usedMiB.Store(500) }, quiet: func(r *revertRuntime) { r.usedMiB.Store(300) }, waits: proto.RevertWaitsMemory},
		"for a guest that is busy": {busy: func(r *revertRuntime) { r.silent.Store(true) }, quiet: func(r *revertRuntime) { r.silent.Store(false) }},
	} {
		t.Run(name, func(t *testing.T) {
			w := larger(t, Config{})
			if tc.busy != nil {
				tc.busy(w.rt)
			}
			w.wants(w.pass(time.Hour, tc.cpus), big, tc.waits)
			if did := w.rt.took(); did != nil {
				t.Fatalf("did %q", did)
			}
			if tc.quiet != nil {
				tc.quiet(w.rt)
			}
			w.wants(w.pass(revertQuiet-revertLook, 0.1), big, "")
			w.wants(w.pass(2*revertLook, 0.1), own, "never")
		})
	}
}

// A minute with one look in it that found work is none.
func TestAQuietMinuteIsWhole(t *testing.T) {
	w := larger(t, Config{})
	w.pass(10*time.Minute, 0)
	for range 10 {
		w.wants(w.pass(revertQuiet-revertLook, 0), size(1, 2048, 8192), "")
		w.pass(revertLook, 1)
	}
	if did := w.rt.took(); did != nil {
		t.Fatalf("did %q", did)
	}
}

// A kernel that keeps the memory is asked again, less and less often. No size
// waits for a restart because of that.
func TestAGuestThatKeepsTheMemory(t *testing.T) {
	w := larger(t, Config{})
	w.rt.old.Store(true) // it also doesn't say what it uses
	w.rt.memErr = errors.New("the guest has 1536 MiB of the 0 it should have")
	w.wants(w.pass(12*time.Minute, 0), size(1, 2048, 8192), proto.RevertWaitsMemory)
	w.entry(func(e *entry) {
		if e.spec.Next != nil || e.reverting.pause != revertPause {
			t.Fatalf("waits for a restart: %+v; tries again after %s", e.spec.Next, e.reverting.pause)
		}
	})
	w.pass(3*time.Hour, 0)
	w.entry(func(e *entry) {
		if e.reverting.pause != maxRevertPause {
			t.Fatalf("tries again after %s", e.reverting.pause)
		}
	})
	w.rt.memErr = nil
	w.wants(w.pass(maxRevertPause+2*revertQuiet, 0), size(1, 512, 8192), "never")
}

func TestASizeForAWhileIsChanged(t *testing.T) {
	big := size(1, 2048, 8192)
	for name, tc := range map[string]struct {
		req   proto.ResizeRequest
		now   proto.Size
		waits string
		late  proto.Size // an hour later
	}{
		"again, for longer":         {proto.ResizeRequest{MemoryMiB: 1024, RevertAfterSec: 1200}, size(1, 1024, 8192), "", size(1, 512, 8192)},
		"only the time":             {proto.ResizeRequest{RevertAfterSec: 1200}, big, "", size(1, 512, 8192)},
		"only the disk":             {proto.ResizeRequest{DiskMiB: 9216}, size(1, 2048, 9216), "", size(1, 512, 9216)},
		"for good":                  {proto.ResizeRequest{MemoryMiB: 2048}, big, "never", big},
		"for good, in another size": {proto.ResizeRequest{MemoryMiB: 1024}, size(1, 1024, 8192), "never", size(1, 1024, 8192)},
		"back at once":              {proto.ResizeRequest{MemoryMiB: 512, RevertAfterSec: 60}, size(1, 512, 8192), "never", size(1, 512, 8192)},
	} {
		t.Run(name, func(t *testing.T) {
			w := larger(t, Config{})
			w.wants(w.resize(tc.req), tc.now, tc.waits)
			if tc.req.RevertAfterSec == 1200 {
				w.wants(w.pass(15*time.Minute, 0), tc.now, "")
			}
			w.wants(w.pass(time.Hour, 0), tc.late, "never")
		})
	}
}

func TestASizeForAWhileThatCantBe(t *testing.T) {
	for name, tc := range map[string]struct {
		req  proto.ResizeRequest
		want error
	}{
		"more than the VM can have": {proto.ResizeRequest{MemoryMiB: 4096, RevertAfterSec: 60}, errNeedsRestart},
		"part of it":                {proto.ResizeRequest{VCPUs: 2, MemoryMiB: 4096, RevertAfterSec: 60}, errNeedsRestart},
		"less memory":               {proto.ResizeRequest{MemoryMiB: 256, RevertAfterSec: 60}, errNotLarger},
		"a smaller disk":            {proto.ResizeRequest{MemoryMiB: 1024, DiskMiB: 1024, RevertAfterSec: 60}, errNotLarger},
		"nothing":                   {proto.ResizeRequest{RevertAfterSec: 60}, errNothingReverts},
		"only more disk":            {proto.ResizeRequest{DiskMiB: 8192, RevertAfterSec: 60}, errNothingReverts},
		"too soon":                  {proto.ResizeRequest{MemoryMiB: 1024, RevertAfterSec: 59}, nil},
		"too late":                  {proto.ResizeRequest{MemoryMiB: 1024, RevertAfterSec: 86401}, nil},
		"with a restart":            {proto.ResizeRequest{MemoryMiB: 1024, RevertAfterSec: 60, Restart: true}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			n, _ := newRevertNode(t, Config{})
			_, err := n.Resize(t.Context(), "sb1", tc.req)
			var se *sizeError
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || tc.want == nil && !errors.As(err, &se) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			s, err := n.Get("sb1")
			if err != nil || s.SizeRevert != nil {
				t.Fatalf("%+v, %v", s, err)
			}
			wantSize(t, s, size(1, 512, 4096), nil)
			if sizes, _ := resized(t, n); sizes != nil {
				t.Fatalf("the gateway heard %v", sizes)
			}
		})
	}
}

// A start from the disk is in its own size, whoever asks for it.
func TestARestartEndsASizeForAWhile(t *testing.T) {
	for name, do := range map[string]func(*Node) error{
		"restart": func(n *Node) error {
			_, err := n.Resize(context.Background(), "sb1", proto.ResizeRequest{Restart: true})
			return err
		},
		"restart with more disk": func(n *Node) error {
			_, err := n.Resize(context.Background(), "sb1", proto.ResizeRequest{DiskMiB: 8192, Restart: true})
			return err
		},
		"rebuild": func(n *Node) error { _, err := n.Rebuild("sb1", proto.RebuildRequest{}); return err },
	} {
		t.Run(name, func(t *testing.T) {
			w := larger(t, Config{})
			if err := do(w.n); err != nil {
				t.Fatal(err)
			}
			if r := awaitRebuild(t, w.n, "sb1"); r.State != proto.RebuildDone {
				t.Fatalf("%+v", r)
			}
			s, err := w.n.Get("sb1")
			if err != nil {
				t.Fatal(err)
			}
			w.wants(s, size(1, 512, 8192), "never")
			if got := w.rt.spec("sb1-b").Size(); got != size(1, 512, 8192) {
				t.Fatalf("started with %+v", got)
			}
			if _, why := resized(t, w.n); !slices.Equal(why, []string{proto.ResizedRequest, proto.ResizedRevert}) {
				t.Fatalf("the gateway heard %v", why)
			}
		})
	}
}

func TestASizeForAWhileAndAPause(t *testing.T) {
	t.Run("when idle it ends", func(t *testing.T) {
		w := larger(t, Config{IdleTimeout: time.Minute, TickInterval: time.Hour})
		w.entry(func(e *entry) {
			long := time.Now().Add(-time.Hour).UnixNano()
			e.lastActive.Store(long)
			e.busyAt.Store(long)
			w.n.reapOne(t.Context(), e)
		})
		s, err := w.n.Get("sb1")
		if err != nil || s.State != proto.StatePaused {
			t.Fatalf("%+v, %v", s, err)
		}
		w.wants(s, size(1, 512, 8192), "never")
	})
	t.Run("a client's leaves it", func(t *testing.T) {
		w := larger(t, Config{})
		s, err := w.n.Pause(t.Context(), "sb1")
		if err != nil {
			t.Fatal(err)
		}
		w.wants(s, size(1, 2048, 8192), "")
	})
}

func TestACopyIsLargerForAsLong(t *testing.T) {
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := larger(t, Config{Snapshots: disk})
	s, err := w.n.Fork(t.Context(), "sb1", "sb2")
	if err != nil {
		t.Fatal(err)
	}
	w.wants(s, size(1, 2048, 8192), "")
	src, err := w.n.Get("sb1")
	if err != nil || !src.SizeRevert.At.Equal(s.SizeRevert.At) {
		t.Fatalf("%+v, %v; the copy has %+v", src, err, s.SizeRevert)
	}
}

// On another node too, which hears of it with the snapshot, and after a sleep.
func TestACopyElsewhereIsLargerForAsLong(t *testing.T) {
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := larger(t, Config{Snapshots: disk})
	snap, err := w.n.SnapshotForFork(t.Context(), "sb1", "sb2")
	if err != nil || snap.SizeRevert == nil {
		t.Fatalf("%+v, %v", snap, err)
	}
	s, err := w.n.RestoreSnapshot(t.Context(), proto.NodeRestoreRequest{ID: "sb2", ManifestPrefix: snap.ManifestPrefix, VCPUs: snap.VCPUs, MemoryMiB: snap.MemoryMiB,
		DiskMiB: snap.DiskMiB, SizeRevert: snap.SizeRevert})
	if err != nil {
		t.Fatal(err)
	}
	w.wants(s, size(1, 2048, 8192), "")
}

// What a node writes down is enough for the next one.
func TestASizeForAWhileIsOnRecord(t *testing.T) {
	w := larger(t, Config{})
	w.entry(func(e *entry) {
		b, err := json.Marshal(e.spec)
		if err != nil {
			t.Fatal(err)
		}
		var spec runtime.Spec
		if err := json.Unmarshal(b, &spec); err != nil {
			t.Fatal(err)
		}
		next := &entry{id: "sb1"}
		next.setSpec(spec)
		if s := next.sizes.Load(); s.now != size(1, 2048, 8192) || s.revert == nil || !s.revert.At.Equal(e.spec.Revert.At) || nextSize(next) != size(1, 512, 8192) {
			t.Fatalf("%+v, starts with %+v", s, nextSize(next))
		}
	})
}

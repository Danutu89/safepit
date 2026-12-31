package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// onMachine makes the runtime's machine one with that much memory and that many
// CPUs, and an empty disk of 100 GiB.
func onMachine(rt *bindRuntime, memoryMiB, cpus int) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.room = func() runtime.Room {
		return runtime.Room{MemoryBytes: 1 << 50, TotalMemory: int64(memoryMiB) << 20, CPUs: cpus, DiskBytes: 100 << 30, TotalDisk: 100 << 30}
	}
}

// gibForAll keeps 1 GiB for the node.
var gibForAll = ResourceSettings{KeepMemoryMiB: 1 << 10, MemoryOvercommit: 1, CPUOvercommit: 4}

// newRoomNode has 3 GiB and 8 vCPUs for its sandboxes.
func newRoomNode(t *testing.T, cfg Config) (*Node, *hookRuntime) {
	t.Helper()
	cfg.Resources, cfg.HibernateAfter = gibForAll, time.Nanosecond
	n, rt := newHookNode(t, cfg)
	onMachine(rt.bindRuntime, 4<<10, 2)
	return n, rt
}

func createSized(n *Node, id string, memoryMiB, vcpus int) error {
	_, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: id, MemoryMiB: memoryMiB, VCPUs: vcpus})
	return err
}

func mustSized(t *testing.T, n *Node, id string, memoryMiB, vcpus int) {
	t.Helper()
	if err := createSized(n, id, memoryMiB, vcpus); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
}

func TestCreateNeedsRoom(t *testing.T) {
	n, rt := newRoomNode(t, Config{})
	mustSized(t, n, "sb1", 2<<10, 1)
	if err := createSized(n, "sb2", 2<<10, 1); !nodeFull(err) {
		t.Errorf("4 GiB of 3: %v", err)
	}
	mustSized(t, n, "sb2", 512, 6)
	if err := createSized(n, "sb3", 256, 2); !nodeFull(err) {
		t.Errorf("9 vCPUs of 8: %v", err)
	}
	mustSized(t, n, "sb3", 512, 1)
	if err := createSized(n, "sb4", 1, 1); !nodeFull(err) {
		t.Errorf("one MiB more than all: %v", err)
	}
	if got := rt.ids(); len(got) != 3 {
		t.Errorf("the runtime has %v", got)
	}
	// Paused, it has its memory still. Deleted, it doesn't.
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := createSized(n, "sb4", 1<<10, 0); !nodeFull(err) {
		t.Errorf("in the place of one that is paused: %v", err)
	}
	if err := n.Destroy(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	mustSized(t, n, "sb4", 512, 1)
}

func TestCreateNeedsDisk(t *testing.T) {
	n, rt := newRoomNode(t, Config{})
	mustSized(t, n, "sb1", 512, 1)
	var free atomic.Int64
	free.Store(5 << 30) // a twentieth of the disk is kept
	rt.mu.Lock()
	rt.room = func() runtime.Room {
		return runtime.Room{MemoryBytes: 1 << 50, TotalMemory: 4 << 30, DiskBytes: free.Load(), TotalDisk: 100 << 30}
	}
	rt.mu.Unlock()
	if err := createSized(n, "sb2", 512, 1); !nodeFull(err) {
		t.Errorf("on a full disk: %v", err)
	}
	free.Store(5<<30 + 1<<20)
	mustSized(t, n, "sb2", 512, 1)
}

func TestNodeThatCountsNothing(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	onMachine(rt.bindRuntime, 1<<10, 1)
	mustSized(t, n, "sb1", 64<<10, 32)
}

// Each takes its room before it starts, so not even all at once get more than
// there is.
func TestRoomHoldsForSimultaneousCreates(t *testing.T) {
	n, rt := newRoomNode(t, Config{})
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch err := createSized(n, fmt.Sprint("sb", i), 512, 1); {
			case err == nil:
				ok.Add(1)
			case !nodeFull(err):
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := len(rt.ids()); ok.Load() != 6 || got != 6 {
		t.Errorf("%d were created, %d run, and there is room for 6", ok.Load(), got)
	}
}

// Only the answer for one that sleeps here has the header: the gateway moves a
// sandbox for it.
func TestFullNodeSaysSo(t *testing.T) {
	n, _ := newRoomNode(t, Config{})
	mustSized(t, n, "sb1", 3<<10, 1)
	post := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/internal/v1/sandboxes"+path, strings.NewReader(body)))
		return w
	}
	full := func(what string, w *httptest.ResponseRecorder, header string) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"code":"node_full"`) || w.Header().Get("Retry-After") == "" || w.Header().Get(proto.HeaderNodeFull) != header {
			t.Errorf("%s: %d %s %v", what, w.Code, w.Body, w.Header())
		}
	}
	full("create", post("", `{"id":"sb2"}`), "")
	full("fork", post("/sb1/fork", `{"new_id":"sb2"}`), "")
	full("forks", post("/sb1/forks", `{"forks":[{"new_id":"sb2"}]}`), "")
	hibernate(t, n, "sb1")
	mustSized(t, n, "sb2", 512, 1)
	n.sbx["sb1"].setPausedBy(proto.PausedByIdle) // so that a request wakes it
	full("exec", post("/sb1/guest/v1/exec", `{"shell":"true"}`), "1")
	full("resume", post("/sb1/resume", ``), "1")
}

func TestForkNeedsRoom(t *testing.T) {
	n, rt := newRoomNode(t, Config{})
	mustSized(t, n, "sb1", 1<<10, 1)
	if _, err := n.ForkMany(t.Context(), "sb1", []proto.NodeForkRequest{{NewID: "f1"}, {NewID: "f2"}, {NewID: "f3"}}); !nodeFull(err) {
		t.Errorf("three copies where two fit: %v", err)
	}
	if got := rt.ids(); len(got) != 1 {
		t.Errorf("some of them are left: %v", got)
	}
	if _, err := n.Fork(t.Context(), "sb1", "f1"); err != nil {
		t.Errorf("one copy: %v", err)
	}
	mustSized(t, n, "sb2", 1<<10, 1)
	if _, err := n.Fork(t.Context(), "sb1", "f2"); !nodeFull(err) {
		t.Errorf("one more copy: %v", err)
	}
}

// One that sleeps takes nothing, and wakes only where it fits. It stays asleep,
// with all that it has, until it does.
func TestWakeNeedsRoom(t *testing.T) {
	n, _ := newRoomNode(t, Config{})
	mustSized(t, n, "sb1", 2<<10, 1)
	hibernate(t, n, "sb1")
	mustSized(t, n, "sb2", 2<<10, 1)
	for range 2 {
		if _, err := n.Resume(t.Context(), "sb1"); !errors.Is(err, errNoRoomToWake) {
			t.Fatalf("woke beside sb2: %v", err)
		}
		if s, err := n.Get("sb1"); err != nil || s.State != proto.StateHibernated {
			t.Fatalf("%+v %v", s, err)
		}
	}
	if err := n.Destroy(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := createSized(n, "sb3", 2<<10, 1); !nodeFull(err) {
		t.Errorf("beside one that woke: %v", err)
	}
}

// While a sandbox wakes, its room is its own already.
func TestRoomOfOneThatWakes(t *testing.T) {
	n, rt := newRoomNode(t, Config{})
	mustSized(t, n, "sb1", 2<<10, 1)
	hibernate(t, n, "sb1")
	var during error
	rt.onRestore = func(context.Context, string) error {
		during = createSized(n, "sb2", 2<<10, 1)
		return errors.New("no")
	}
	if _, err := n.Resume(t.Context(), "sb1"); err == nil {
		t.Fatal("woke")
	}
	if !nodeFull(during) {
		t.Errorf("a create in the middle of a wake: %v", during)
	}
	rt.onRestore = nil
	mustSized(t, n, "sb2", 2<<10, 1) // it did not wake, and holds nothing
}

// A place that is held for a sandbox that comes from another node is as good as
// taken, if it is to run here.
func TestMoveNeedsRoom(t *testing.T) {
	p := newMovePair(t)
	p.b.cfg.Resources = gibForAll
	onMachine(p.b.rt.bindRuntime, 4<<10, 2)
	createNoted(t, p.a, "sb1")
	o := mustStep[proto.MoveOffer](t, p.a, "sb1", "ask", proto.MoveAsk{MoveID: moveID})
	var needs moveNeeds
	if err := json.Unmarshal(o.Needs, &needs); err != nil {
		t.Fatal(err)
	}
	needs.Size.MemoryMiB, needs.Memory = 2<<10, 2<<30
	reserve := func(id string, wake bool, needs moveNeeds) (int, string) {
		t.Helper()
		b, err := json.Marshal(needs)
		if err != nil {
			t.Fatal(err)
		}
		_, code, body := moveStep[struct{}](t, p.b, id, "reserve", proto.MoveReserve{MoveID: moveID, Needs: b, Wake: wake})
		return code, body
	}
	mustSized(t, p.b.Node, "other", 2<<10, 1)
	if code, body := reserve("sb1", false, needs); code != http.StatusConflict || !strings.Contains(body, proto.CodeMoveFull) {
		t.Errorf("one that runs, where it doesn't fit: %d %s", code, body)
	}
	asleep := needs
	asleep.Memory = 0
	if code, body := reserve("sb1", true, asleep); code != http.StatusConflict || !strings.Contains(body, proto.CodeMoveFull) {
		t.Errorf("one that comes to wake: %d %s", code, body)
	}
	if code, body := reserve("sb1", false, asleep); code != http.StatusOK {
		t.Errorf("one that stays asleep: %d %s", code, body)
	}
	if err := p.b.Destroy(t.Context(), "other"); err != nil {
		t.Fatal(err)
	}
	if code, body := reserve("sb1", true, asleep); code != http.StatusOK {
		t.Fatalf("once there is room: %d %s", code, body)
	}
	if err := createSized(p.b.Node, "other", 2<<10, 1); !nodeFull(err) {
		t.Errorf("in a place that is held: %v", err)
	}
	settle(t, p.b, "sb1", false)
	mustSized(t, p.b.Node, "other", 2<<10, 1)
}

// One that ran keeps its room where it was until it is known where it is, so it
// can go on there.
func TestMoveThatFailsHasItsRoomBack(t *testing.T) {
	p := newMovePair(t)
	p.a.cfg.Resources = gibForAll
	onMachine(p.a.rt.bindRuntime, 1<<10+256, 2) // 256 MiB: sb1, as createNoted makes it
	createNoted(t, p.a, "sb1")
	p.offer(t, "sb1")
	p.out(t, "sb1")
	if err := createSized(p.a.Node, "other", 128, 1); !nodeFull(err) {
		t.Errorf("in the place of one that may come back: %v", err)
	}
	settle(t, p.b, "sb1", false)
	if s := settle(t, p.a, "sb1", true); s.State != proto.StateRunning || s.Error != "" {
		t.Errorf("%+v", s)
	}
	usableOn(t, "sb1", p.a, p.b)
}

// The next process of a node counts what it took over.
func TestRoomAfterAHandover(t *testing.T) {
	k := startMover(t, "n1", hostDisk{t.TempDir(), t.TempDir()}, newKeptMachine(t))
	createNoted(t, k, "sb1")
	next := handOver(t, k).next
	next.cfg.Resources = gibForAll
	onMachine(next.rt.bindRuntime, 1<<10+512, 2)
	if err := createSized(next.Node, "sb2", 257, 1); !nodeFull(err) {
		t.Errorf("beside the 256 MiB of sb1: %v", err)
	}
	mustSized(t, next.Node, "sb2", 256, 1)
}

func TestNodeSaysWhatItHas(t *testing.T) {
	n, _ := newRoomNode(t, Config{})
	res := n.resources()
	if res == nil || res.MemoryMiB != 4<<10 || res.KeepMemoryMiB != 1<<10 || res.CPUs != 2 || res.DiskMiB != 100<<10 || res.KeepDiskMiB != 5<<10 || !res.Sane() {
		t.Fatalf("%+v", res)
	}
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/internal/v1/info", nil))
	if !strings.Contains(w.Body.String(), `"memory_mib":4096`) {
		t.Errorf("info: %s", w.Body)
	}
	// A runtime that doesn't know its machine says nothing, and refuses nothing.
	plain := New(Config{Runtime: &plainRuntime{}})
	defer plain.Close()
	if res := plain.resources(); res != nil {
		t.Errorf("%+v", res)
	}
	for total, want := range map[int64]int64{1 << 10: 256, 16 << 10: 1 << 10, 256 << 10: 4 << 10} {
		if got := keepMemory(total); got != want {
			t.Errorf("of %d MiB a node keeps %d, want %d", total, got, want)
		}
	}
}

// What a guest answers can't make the gateway move its sandbox.
func TestGuestCantSayThatItsNodeIsFull(t *testing.T) {
	n := startMover(t, "n1", hostDisk{t.TempDir(), t.TempDir()}, newKeptMachine(t), func(_ *Config, rt *keptRuntime) {
		rt.wrap = func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/v1/files") {
					h.ServeHTTP(w, r)
					return
				}
				w.Header().Set(proto.HeaderNodeFull, "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, `{"code":"node_full"}`)
			})
		}
	})
	mustCreate(t, n.Node, "sb1")
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/internal/v1/sandboxes/sb1/guest/v1/files", nil))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get(proto.HeaderNodeFull) != "" {
		t.Errorf("%d %v", w.Code, w.Header())
	}
}

package node

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// hookRuntime is bindRuntime with a hook in front of each operation: a hook
// that returns an error makes the operation fail without running it.
type hookRuntime struct {
	*bindRuntime
	onCreate, onPause, onResume, onDestroy, onRestore func(ctx context.Context, id string) error
	onSnapshot                                        func(ctx context.Context, id, prefix string) error
	onDial                                            func(id string)
	dial                                              func(ctx context.Context) (net.Conn, error) // instead of the real guest

	liveMu sync.Mutex
	live   map[string]bool // what the runtime really has running
	ended  map[string]string

	cpus *cpuMachine // nil: it can't limit CPUs
}

func (r *hookRuntime) set(id string, on bool) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	if on {
		r.live[id] = true
	} else {
		delete(r.live, id)
	}
}

// end makes the sandbox end by itself, as Exited tells.
func (r *hookRuntime) end(id, reason string) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	if r.ended == nil {
		r.ended = map[string]string{}
	}
	r.ended[id] = reason
}

func (r *hookRuntime) Exited(id string) (string, bool) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	reason, ok := r.ended[id]
	return reason, ok && r.live[id]
}

func (r *hookRuntime) isLive(id string) bool {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	return r.live[id]
}

func (r *hookRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	if r.onCreate != nil {
		if err := r.onCreate(ctx, spec.ID); err != nil {
			return nil, err
		}
	}
	in, err := r.bindRuntime.Create(ctx, spec)
	if err == nil {
		r.set(spec.ID, true)
	}
	return in, err
}

func (r *hookRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	if r.onRestore != nil {
		if err := r.onRestore(ctx, spec.ID); err != nil {
			return nil, err
		}
	}
	in, err := r.bindRuntime.Restore(ctx, spec, store, m)
	if err == nil {
		r.set(spec.ID, true)
	}
	return in, err
}

func (r *hookRuntime) Pause(ctx context.Context, id string) error {
	if r.onPause != nil {
		return r.onPause(ctx, id)
	}
	return nil
}

func (r *hookRuntime) Resume(ctx context.Context, id string) error {
	if r.onResume != nil {
		return r.onResume(ctx, id)
	}
	return nil
}

func (r *hookRuntime) Destroy(ctx context.Context, id string) error {
	if r.onDestroy != nil {
		if err := r.onDestroy(ctx, id); err != nil {
			return err
		}
	}
	r.set(id, false)
	r.cpus.ended(id)
	return r.bindRuntime.Destroy(ctx, id)
}

func (r *hookRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	if r.onDial != nil {
		r.onDial(id)
	}
	if r.dial != nil {
		return r.dial(ctx)
	}
	return r.bindRuntime.Dial(ctx, id, port)
}

// Snapshot writes one blob and a manifest, like the real runtimes.
func (r *hookRuntime) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	if _, err := store.Put(ctx, prefix+"mem.bin", strings.NewReader("mem of "+id)); err != nil {
		return nil, err
	}
	if r.onSnapshot != nil {
		if err := r.onSnapshot(ctx, id, prefix); err != nil {
			return nil, err
		}
	}
	m := &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Parts: map[string]string{"mem": prefix + "mem.bin"}}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

// ctxStore refuses to work for a cancelled request, like S3 does.
type ctxStore struct{ snapshot.SnapshotStore }

func (s ctxStore) List(ctx context.Context, prefix string) ([]snapshot.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.SnapshotStore.List(ctx, prefix)
}

func (s ctxStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.SnapshotStore.Delete(ctx, key)
}

func newHookNode(t testing.TB, cfg Config) (*Node, *hookRuntime) {
	t.Helper()
	rt := &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}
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

func mustCreate(t testing.TB, n *Node, id string) {
	t.Helper()
	if _, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: id}); err != nil {
		t.Fatal(err)
	}
}

// Simultaneous creates must not go over the node's capacity.
func TestCapacityHoldsForSimultaneousCreates(t *testing.T) {
	const capacity, tries = 2, 16
	n, _ := newHookNode(t, Config{Capacity: capacity})
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb" + string(rune('a'+i))}); err == nil {
				ok.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := ok.Load(); got != capacity {
		t.Fatalf("%d sandboxes created on a node with capacity %d", got, capacity)
	}
}

// A local fork takes a place on the node too.
func TestForkRespectsCapacity(t *testing.T) {
	n, _ := newHookNode(t, Config{Capacity: 1})
	mustCreate(t, n, "sb1")
	if _, err := n.Fork(context.Background(), "sb1", "sb2"); err == nil {
		t.Fatal("fork went over the node's capacity")
	}
	if n.Count() != 1 {
		t.Fatalf("count = %d", n.Count())
	}
}

// An operation that waited for a create that failed must see "not found",
// not work on what is left of the entry.
func TestOperationsOnAFailedCreate(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	entered, release := make(chan struct{}), make(chan struct{})
	rt.onCreate = func(ctx context.Context, id string) error {
		close(entered)
		<-release
		return errors.New("no")
	}
	created := make(chan error, 1)
	go func() {
		_, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb1"})
		created <- err
	}()
	<-entered
	ops := map[string]func() error{
		"egress":  func() error { return n.SetEgress("sb1", proto.EgressPolicy{}) },
		"destroy": func() error { return n.Destroy(context.Background(), "sb1") },
		"resume":  func() error { _, err := n.Resume(context.Background(), "sb1"); return err },
		"pause":   func() error { _, err := n.Pause(context.Background(), "sb1"); return err },
		"fork":    func() error { _, err := n.Fork(context.Background(), "sb1", "sb2"); return err },
	}
	type result struct {
		name string
		err  error
	}
	results := make(chan result, len(ops))
	var ready sync.WaitGroup
	for name, op := range ops {
		ready.Add(1)
		go func() {
			ready.Done()
			results <- result{name, op()}
		}()
	}
	ready.Wait()
	time.Sleep(20 * time.Millisecond) // let them reach the entry's lock
	close(release)
	if err := <-created; err == nil {
		t.Fatal("create succeeded")
	}
	for range ops {
		if r := <-results; !errors.Is(r.err, runtime.ErrNotFound) {
			t.Errorf("%s: %v, want not found", r.name, r.err)
		}
	}
}

func blobs(t *testing.T, n *Node, prefix string) []string {
	t.Helper()
	infos, err := n.cfg.Snapshots.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, in := range infos {
		keys = append(keys, in.Key)
	}
	return keys
}

// A caller that goes away while the sandbox starts gets no sandbox: nobody
// would ever delete it.
func TestCancelledCallerLeavesNoSandbox(t *testing.T) {
	starts := map[string]func(ctx context.Context, n *Node) error{
		"create": func(ctx context.Context, n *Node) error {
			_, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb2"})
			return err
		},
		"fork": func(ctx context.Context, n *Node) error {
			_, err := n.Fork(ctx, "sb1", "sb2")
			return err
		},
		"restore": func(ctx context.Context, n *Node) error {
			res, err := n.SnapshotForFork(context.Background(), "sb1", "sb2")
			if err != nil {
				return err
			}
			_, err = n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{ID: "sb2", ManifestPrefix: res.ManifestPrefix})
			return err
		},
	}
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			n, rt := newHookNode(t, Config{})
			mustCreate(t, n, "sb1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The runtime finishes its work, but the caller is gone by then.
			gone := func(_ context.Context, id string) error {
				if id == "sb2" {
					cancel()
				}
				return nil
			}
			rt.onCreate, rt.onRestore = gone, gone
			rt.onDestroy = func(ctx context.Context, id string) error { return ctx.Err() }
			if err := start(ctx, n); err == nil {
				t.Fatal("succeeded for a caller that is gone")
			}
			if rt.isLive("sb2") {
				t.Error("the runtime still runs the sandbox")
			}
			if _, err := n.Get("sb2"); !errors.Is(err, runtime.ErrNotFound) {
				t.Errorf("get: %v, want not found", err)
			}
			if got := blobs(t, n, "sandboxes/sb2/"); len(got) != 0 {
				t.Errorf("left in the store: %v", got)
			}
		})
	}
}

// Deleting a sandbox goes through even if the caller doesn't wait for it,
// snapshots included.
func TestCancelledDestroyFinishes(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	if _, err := n.cfg.Runtime.Snapshot(context.Background(), "sb1", n.cfg.Snapshots, "sandboxes/sb1/hibernate/"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.onDestroy = func(ctx context.Context, id string) error {
		cancel()
		return ctx.Err()
	}
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := blobs(t, n, "sandboxes/sb1/"); len(got) != 0 {
		t.Fatalf("left in the store: %v", got)
	}
}

// The runtime may have paused the VM although the caller went away before
// the answer. The node must not go on believing it runs.
func TestCancelledPauseAndResumeKeepTheRightState(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	paused := false
	call := func(to bool, cancel context.CancelFunc) func(context.Context, string) error {
		return func(ctx context.Context, id string) error {
			paused = to
			cancel()
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.onPause = call(true, cancel)
	n.Pause(ctx, "sb1")
	if s, err := n.Get("sb1"); err != nil || (s.State == proto.StatePaused) != paused {
		t.Fatalf("after pause: state %s, runtime paused %v (%v)", s.State, paused, err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	rt.onResume = call(false, cancel)
	n.Resume(ctx, "sb1")
	if s, err := n.Get("sb1"); err != nil || (s.State == proto.StatePaused) != paused {
		t.Fatalf("after resume: state %s, runtime paused %v (%v)", s.State, paused, err)
	}
}

// When only the last step of a hibernation fails, the next tick finishes it
// instead of writing the whole memory to the store again.
func TestHibernateRetriesOnlyTheDestroy(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	if _, err := n.Pause(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	snapshots, fail := 0, true
	rt.onSnapshot = func(context.Context, string, string) error { snapshots++; return nil }
	rt.onDestroy = func(context.Context, string) error {
		if fail {
			return errors.New("busy")
		}
		return nil
	}
	n.reap(context.Background())
	if s, _ := n.Get("sb1"); s.State != proto.StatePaused {
		t.Fatalf("state after a failed destroy: %s", s.State)
	}
	fail = false
	n.reap(context.Background())
	if s, _ := n.Get("sb1"); s.State != proto.StateHibernated {
		t.Fatalf("state after the retry: %s", s.State)
	}
	if snapshots != 1 {
		t.Fatalf("%d snapshots, want 1", snapshots)
	}
}

// A snapshot kept from a hibernation that didn't finish is out of date as
// soon as the sandbox runs again.
func TestHibernateSnapshotIsNotReusedAfterResume(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	ctx := context.Background()
	snapshots := 0
	rt.onSnapshot = func(context.Context, string, string) error { snapshots++; return nil }
	rt.onDestroy = func(context.Context, string) error { return errors.New("busy") }
	n.Pause(ctx, "sb1")
	n.reap(ctx)
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	rt.onDestroy = nil
	n.Pause(ctx, "sb1")
	n.reap(ctx)
	if s, _ := n.Get("sb1"); s.State != proto.StateHibernated {
		t.Fatalf("state: %s", s.State)
	}
	if snapshots != 2 {
		t.Fatalf("%d snapshots, want 2: the second hibernation must save the current memory", snapshots)
	}
}

// The memory a fork is made from isn't kept in the store: it is as large as
// the sandbox and holds what the sandbox had in memory.
func TestForkLeavesNoSnapshot(t *testing.T) {
	ctx := context.Background()
	for _, failing := range []bool{false, true} {
		n, rt := newHookNode(t, Config{})
		mustCreate(t, n, "sb1")
		if failing {
			rt.onRestore = func(context.Context, string) error { return errors.New("no") }
		}
		if _, err := n.Fork(ctx, "sb1", "sb2"); (err != nil) != failing {
			t.Fatalf("fork: %v", err)
		}
		if got := blobs(t, n, "sandboxes/"); len(got) != 0 {
			t.Errorf("failing=%v: left in the store: %v", failing, got)
		}
		rt.onSnapshot = func(context.Context, string, string) error { return errors.New("no") }
		if _, err := n.Fork(ctx, "sb1", "sb3"); err == nil {
			t.Fatal("fork without a snapshot")
		}
		if _, err := n.SnapshotForFork(ctx, "sb1", "sb4"); err == nil {
			t.Fatal("snapshot for a fork succeeded")
		}
		if got := blobs(t, n, "sandboxes/"); len(got) != 0 {
			t.Errorf("after a failed snapshot: left in the store: %v", got)
		}
	}
}

// Forking a hibernated sandbox reads its snapshot: the source must not wake
// up, change or go away in the meantime, and keeps its snapshot.
func TestForkOfHibernatedSandboxHoldsTheSource(t *testing.T) {
	ctx := context.Background()
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	n.Pause(ctx, "sb1")
	n.reap(ctx)
	destroyed := make(chan error, 1)
	rt.onRestore = func(ctx context.Context, id string) error {
		go func() { destroyed <- n.Destroy(ctx, "sb1") }()
		time.Sleep(20 * time.Millisecond) // what a destroy would need
		if got := blobs(t, n, "sandboxes/sb1/"); len(got) != 2 {
			t.Errorf("the source's snapshot changed during the fork: %v", got)
		}
		return nil
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	if err := <-destroyed; err != nil {
		t.Fatal(err)
	}
}

// A policy change on the source must not reach a fork.
func TestForkHasItsOwnPolicy(t *testing.T) {
	ctx := context.Background()
	n, _ := newHookNode(t, Config{})
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Egress: &proto.EgressPolicy{AllowDomains: []string{"a.test"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	src, _ := n.get("sb1")
	fork, _ := n.get("sb2")
	if src.policy == fork.policy || &src.policy.AllowDomains[0] == &fork.policy.AllowDomains[0] {
		t.Fatal("the fork shares the source's policy")
	}
}

// Taking a snapshot resets the VM's vsock connections (Firecracker does so
// to be able to restore them): the node must not send the next request on
// one of them.
func TestSnapshotDropsIdleGuestConnections(t *testing.T) {
	ctx := context.Background()
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	var dials atomic.Int32
	rt.onDial = func(id string) {
		if id == "sb1" {
			dials.Add(1)
		}
	}
	e, _ := n.get("sb1")
	status := func() {
		t.Helper()
		if _, err := e.guestCli.Status(ctx); err != nil {
			t.Fatal(err)
		}
	}
	status()
	before := dials.Load()
	if status(); dials.Load() != before {
		t.Fatal("connections aren't reused at all: the test proves nothing")
	}
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	if status(); dials.Load() == before {
		t.Error("a connection from before the fork was used after it")
	}
	before = dials.Load()
	if _, err := n.SnapshotForFork(ctx, "sb1", "sb3"); err != nil {
		t.Fatal(err)
	}
	if status(); dials.Load() == before {
		t.Error("a connection from before the snapshot was used after it")
	}
}

// The state is wanted by dashboards and by the gateway: asking for it must
// not wait for a hibernation that takes minutes.
func TestStateIsReadableDuringAHibernation(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	mustCreate(t, n, "sb1")
	n.Pause(context.Background(), "sb1")
	rt.onSnapshot = func(context.Context, string, string) error {
		got := make(chan string, 2)
		go func() {
			s, err := n.Get("sb1")
			if err != nil {
				t.Error(err)
			} else {
				got <- s.State
			}
			got <- n.List()[0].State
		}()
		for range 2 {
			select {
			case s := <-got:
				if s != proto.StatePaused {
					t.Errorf("state: %s", s)
				}
			case <-time.After(2 * time.Second):
				t.Error("blocked by the hibernation")
				return nil
			}
		}
		return nil
	}
	n.reap(context.Background())
}

// Interception turned on while a sandbox is paused must reach the guest
// when it runs again, or all its HTTPS fails with an unknown CA.
func TestEgressChangedWhilePausedReachesTheGuest(t *testing.T) {
	ctx := context.Background()
	for _, paused := range []bool{false, true} {
		n, _ := newHookNode(t, Config{})
		mustCreate(t, n, "sb1")
		if paused {
			n.Pause(ctx, "sb1")
		}
		if err := n.SetEgress("sb1", proto.EgressPolicy{InterceptTLS: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := n.Resume(ctx, "sb1"); err != nil {
			t.Fatal(err)
		}
		e, _ := n.get("sb1")
		if ca, err := e.guestCli.ReadFile(ctx, caCertPath); err != nil || len(ca) == 0 {
			t.Errorf("paused=%v: CA in the guest: %v", paused, err)
		}
		res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cmd: []string{"printenv", "SAFEPIT_CA_CERT"}})
		if err != nil || strings.TrimSpace(res.Stdout) != caCertPath {
			t.Errorf("paused=%v: SAFEPIT_CA_CERT = %+v, %v", paused, res, err)
		}
	}
}

// The code in a sandbox can replace the agent: an answer that never ends must
// not fill the node's memory.
func TestGuestAnswerIsBounded(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"hostname":"`)
		chunk := []byte(strings.Repeat("a", 1<<20))
		for sent.Load() < 256<<20 {
			c, err := w.Write(chunk)
			sent.Add(int64(c))
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	rt.dial = func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	n.mu.Lock()
	e := n.sbx["sb1"]
	n.mu.Unlock()
	e.guestRT.CloseIdleConnections()
	if _, err := e.guestCli.Status(context.Background()); err == nil {
		t.Fatal("an endless answer was accepted")
	}
	srv.CloseClientConnections()
	if got := sent.Load(); got > 64<<20 {
		t.Fatalf("read %d MiB from the guest", got>>20)
	}
}

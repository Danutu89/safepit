package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// sizedLocal is a movableLocal on a machine that is said to be that big. It counts
// the memory of what it runs, by itself: neither the node nor the gateway tell it.
type sizedLocal struct {
	movableLocal
	memoryMiB int64
	cpus      int

	mu          sync.Mutex
	has         map[string]int64
	taken, most int64
}

func (r *sizedLocal) Room() (runtime.Room, error) {
	return runtime.Room{MemoryBytes: r.memoryMiB << 20, TotalMemory: r.memoryMiB << 20, CPUs: r.cpus, DiskBytes: 1 << 40, TotalDisk: 1 << 40}, nil
}

func (r *sizedLocal) starts(spec runtime.Spec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.taken += int64(spec.MemoryMiB) - r.has[spec.ID]
	r.has[spec.ID] = int64(spec.MemoryMiB)
	r.most = max(r.most, r.taken)
}

func (r *sizedLocal) ended(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.taken -= r.has[id]
	delete(r.has, id)
}

func (r *sizedLocal) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	r.starts(spec)
	in, err := r.movableLocal.Create(ctx, spec)
	if err != nil {
		r.ended(spec.ID)
	}
	return in, err
}

func (r *sizedLocal) Restore(ctx context.Context, spec runtime.Spec, st snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	r.starts(spec)
	in, err := r.movableLocal.Restore(ctx, spec, st, m)
	if err != nil {
		r.ended(spec.ID)
	}
	return in, err
}

func (r *sizedLocal) Destroy(ctx context.Context, id string) error {
	err := r.movableLocal.Destroy(ctx, id)
	if err == nil {
		r.ended(id)
	}
	return err
}

func (r *sizedLocal) use() (sandboxes int, taken, most int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.has), r.taken, r.most
}

// addSized joins a node with so many GiB, of which it keeps some, that both
// gateways reach directly.
func (env *haEnv) addSized(id string, gib, keepGiB, cpus int, change ...func(*node.Config)) (*sizedLocal, *node.Node) {
	env.t.Helper()
	local, err := runtime.NewLocal(filepath.Join(env.dir, id))
	if err != nil {
		env.t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(env.dir, "shared-snapshots"))
	if err != nil {
		env.t.Fatal(err)
	}
	rt := &sizedLocal{movableLocal: movableLocal{local}, memoryMiB: int64(gib) << 10, cpus: cpus, has: map[string]int64{}}
	cfg := node.Config{ID: id, Runtime: rt, Snapshots: snaps, StateDir: filepath.Join(env.dir, id+"-state"), Resources: node.DefaultResources,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cfg.Resources.KeepMemoryMiB = keepGiB << 10
	for _, c := range change {
		c(&cfg)
	}
	n := node.New(cfg)
	ctx, cancel := context.WithCancel(env.ctx)
	srv := httptest.NewServer(n.Handler())
	env.t.Cleanup(func() { cancel(); srv.Close(); n.Close() })
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: env.front.URL(), JoinToken: env.a.JoinToken, AdvertiseURL: srv.URL}); err != nil {
		env.t.Fatal(err)
	}
	return rt, n
}

// sizedHA is two gateways, on Postgres with SAFEPIT_TEST_POSTGRES_DSN, whose only
// nodes will be those that the test adds.
func sizedHA(t *testing.T) *haEnv {
	t.Helper()
	env := startHA(t, haOpts{network: true})
	if err := env.a.Store.SetNodeCordoned(t.Context(), "node1", true); err != nil {
		t.Fatal(err)
	}
	return env
}

// 500 clients create a sandbox at the same moment, half of them through each
// gateway, on nodes that have room for exactly that many: all get one, and no node
// ever gives out more memory than it has. The next one is refused.
func TestSimultaneousCreatesFillTheNodes(t *testing.T) {
	env := sizedHA(t)
	const all = 500
	room := map[string]int{"small1": 15, "small2": 15, "big1": 235, "big2": 235} // GiB for sandboxes
	nodes := map[string]*sizedLocal{}
	for id, gib := range room {
		total, cpus := 16, 8
		if strings.HasPrefix(id, "big") {
			total, cpus = 256, 64
		}
		nodes[id], _ = env.addSized(id, total, total-gib, cpus)
	}

	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 3 * time.Minute}
	defer hc.CloseIdleConnections()
	create := func(a *api) (int, string) {
		req, _ := http.NewRequestWithContext(t.Context(), "POST", a.base+"/v1/sandboxes", strings.NewReader(`{"memory_mib":1024,"vcpus":1}`))
		req.Header.Set("Authorization", "Bearer "+a.key)
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	start := make(chan struct{})
	answers := make(chan string, all)
	for i := range all {
		go func() {
			<-start
			code, body := create([]*api{env.apiA, env.apiB}[i%2])
			answers <- fmt.Sprintf("%d %s", code, body)
		}()
	}
	begin := time.Now()
	close(start)
	failed := map[string]int{}
	for range all {
		if got := <-answers; !strings.HasPrefix(got, "201 ") {
			failed[got]++
		}
	}
	t.Logf("%d creates in %s", all, time.Since(begin).Round(time.Millisecond))
	if len(failed) != 0 {
		t.Errorf("failed while there was room: %v", failed)
	}

	load, err := env.a.Store.LoadByNode(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for id, rt := range nodes {
		n, taken, most := rt.use()
		if want := int64(room[id]) << 10; most > want || taken != want || n != room[id] {
			t.Errorf("%s runs %d with %d MiB, at most %d, and has %d MiB for them", id, n, taken, most, want)
		}
		if l := load[id]; l.Sandboxes != room[id] || l.Taken != (proto.Room{MemoryMiB: int64(room[id]) << 10, VCPUs: int64(room[id])}) || l.Starting != 0 {
			t.Errorf("%s on record: %+v", id, l)
		}
	}
	for _, a := range []*api{env.apiA, env.apiB} {
		if code, body := create(a); code != http.StatusServiceUnavailable || !strings.Contains(body, `"retryable":true`) {
			t.Errorf("one more: %d %s", code, body)
		}
	}
	if sbs, err := env.a.Store.ListSandboxes(t.Context(), "o1"); err != nil || len(sbs) != all {
		t.Errorf("%d on record, %v", len(sbs), err)
	}
}

// A sandbox that sleeps on a node that filled up in the meantime wakes on another
// one, with its files, for a client of either gateway. When that one is full as
// well, it sleeps on until there is room.
func TestWakeOnAnotherNode(t *testing.T) {
	env := sizedHA(t)
	first, n1 := env.addSized("n1", 16, 15, 8, func(c *node.Config) { c.HibernateAfter, c.TickInterval = 10*time.Millisecond, 10*time.Millisecond })
	go n1.Run(env.ctx)
	size := map[string]any{"memory_mib": 1024}
	make1 := func() (id string) {
		t.Helper()
		var sb proto.Sandbox
		if code := env.apiA.do("POST", "/v1/sandboxes", size, &sb); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		return sb.ID
	}
	sleeper := make1()
	if res, err := env.apiA.sandbox(sleeper).Exec(t.Context(), proto.ExecRequest{Shell: "echo kept > note"}); err != nil || res.ExitCode != 0 {
		t.Fatal(res, err)
	}
	if code := env.apiA.do("POST", "/v1/sandboxes/"+sleeper+"/pause", nil, nil); code != http.StatusOK {
		t.Fatalf("pause: %d", code)
	}
	waitFor(t, 40*time.Second, "it sleeps, on record too", func() bool { // that is with a heartbeat
		sb, err := env.a.Store.GetSandbox(t.Context(), sleeper)
		return err == nil && sb.State == proto.StateHibernated
	})
	make1() // in its place
	resume := func(a *api) int { return a.do("POST", "/v1/sandboxes/"+sleeper+"/resume", nil, nil) }
	if code := resume(env.apiB); code != http.StatusServiceUnavailable {
		t.Fatalf("resume without room anywhere: %d", code)
	}
	if n, _, _ := first.use(); n != 1 {
		t.Fatalf("%d run on n1", n)
	}

	second, _ := env.addSized("n2", 16, 15, 8)
	waitFor(t, 30*time.Second, "it wakes", func() bool { return resume(env.apiB) == http.StatusOK })
	res, err := env.apiA.sandbox(sleeper).Exec(t.Context(), proto.ExecRequest{Shell: "cat note"})
	if err != nil || res.Stdout != "kept\n" {
		t.Errorf("%+v %v", res, err)
	}
	if sb, err := env.a.Store.GetSandbox(t.Context(), sleeper); err != nil || sb.NodeID != "n2" {
		t.Errorf("%+v %v", sb, err)
	}
	for id, rt := range map[string]*sizedLocal{"n1": first, "n2": second} {
		if n, _, most := rt.use(); n != 1 || most > 1<<10 {
			t.Errorf("%s runs %d, and had at most %d MiB out", id, n, most)
		}
	}
}

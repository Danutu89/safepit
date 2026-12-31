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

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// poolNode is a node of a provider, which can be switched off.
type poolNode struct {
	*sizedLocal
	off func() // at once, without a word to the gateways
}

// addPool joins a node with labels that has 15 GiB for sandboxes, or as many as
// gib says, and that both gateways reach directly.
func (env *haEnv) addPool(id, labels string, gib int) poolNode {
	env.t.Helper()
	local, err := runtime.NewLocal(filepath.Join(env.dir, id))
	if err != nil {
		env.t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(env.dir, "shared-snapshots"))
	if err != nil {
		env.t.Fatal(err)
	}
	rt := &sizedLocal{movableLocal: movableLocal{local}, memoryMiB: int64(gib+1) << 10, cpus: 64, has: map[string]int64{}}
	cfg := node.Config{ID: id, Runtime: rt, Snapshots: snaps, StateDir: filepath.Join(env.dir, id+"-state"), Resources: node.DefaultResources,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cfg.Resources.KeepMemoryMiB = 1 << 10
	if err := cfg.Labels.Set(labels); err != nil {
		env.t.Fatal(err)
	}
	n := node.New(cfg)
	ctx, cancel := context.WithCancel(env.ctx)
	srv := httptest.NewServer(n.Handler())
	off := sync.OnceFunc(func() { cancel(); srv.CloseClientConnections(); srv.Close() })
	env.t.Cleanup(func() { off(); n.Close() })
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: env.front.URL(), JoinToken: env.a.JoinToken, AdvertiseURL: srv.URL}); err != nil {
		env.t.Fatal(err)
	}
	return poolNode{sizedLocal: rt, off: off}
}

func (env *haEnv) pools(p proto.OwnerPools) {
	env.t.Helper()
	if _, err := gateway.ChangeOwner(env.t.Context(), env.a.Store, "o1", proto.UpdateOwnerRequest{Pools: &p}); err != nil {
		env.t.Fatal(err)
	}
}

// createAll makes so many sandboxes of 1 GiB at the same moment, half of them
// through each gateway, and returns those that were not made, by their answer.
func (env *haEnv) createAll(n int) (failed map[string]int) {
	env.t.Helper()
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Minute}
	defer hc.CloseIdleConnections()
	var mu sync.Mutex
	var wg sync.WaitGroup
	failed = map[string]int{}
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := []*api{env.apiA, env.apiB}[i%2]
			req, _ := http.NewRequestWithContext(env.t.Context(), "POST", a.base+"/v1/sandboxes", strings.NewReader(`{"memory_mib":1024,"vcpus":1}`))
			req.Header.Set("Authorization", "Bearer "+a.key)
			<-start
			got := ""
			if resp, err := hc.Do(req); err != nil {
				got = err.Error()
			} else {
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusCreated {
					return
				}
				got = fmt.Sprint(resp.StatusCode, " ", string(b))
			}
			mu.Lock()
			defer mu.Unlock()
			failed[got]++
		}()
	}
	close(start)
	wg.Wait()
	return failed
}

var vm, metal = proto.NodeLabels{"kind": "vm"}, proto.NodeLabels{"kind": "metal"}

// An owner who prefers virtual machines gets on bare metal exactly what doesn't fit
// on them, though that is much emptier, and one who may only use them never does.
func TestPoolsOfAnOwner(t *testing.T) {
	env := sizedHA(t)
	vm1, vm2, big := env.addPool("vm1", "kind=vm,provider=a", 15), env.addPool("vm2", "kind=vm,provider=b", 15), env.addPool("metal1", "kind=metal,provider=b", 255)
	runs := func(what string, onVMs, onMetal int) {
		t.Helper()
		a, _, most1 := vm1.use()
		b, _, most2 := vm2.use()
		c, _, _ := big.use()
		if a+b != onVMs || c != onMetal || max(most1, most2) > 15<<10 {
			t.Fatalf("%s: %d and %d on virtual machines, %d on metal, want %d and %d", what, a, b, c, onVMs, onMetal)
		}
	}

	env.pools(proto.OwnerPools{Allow: []proto.NodeLabels{vm}})
	if failed := env.createAll(20); len(failed) != 0 {
		t.Fatal(failed)
	}
	runs("only virtual machines", 20, 0)
	failed := env.createAll(20)
	refused := 0
	for answer, n := range failed {
		if !strings.HasPrefix(answer, "503 ") {
			t.Errorf("%d times %s", n, answer)
		}
		refused += n
	}
	if refused != 10 {
		t.Errorf("%d of 20 were refused, and 10 have room: %v", refused, failed)
	}
	runs("full", 30, 0)

	env.pools(proto.OwnerPools{Prefer: []proto.NodeLabels{vm}})
	if failed := env.createAll(8); len(failed) != 0 {
		t.Error(failed)
	}
	runs("what doesn't fit", 30, 8)
	// A place on a virtual machine is taken again before one on metal.
	all, err := env.a.Store.ListSandboxes(t.Context(), "o1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sb := range all {
		if sb.NodeID == "vm1" {
			if code := env.apiB.do("DELETE", "/v1/sandboxes/"+sb.ID, nil, nil); code/100 != 2 {
				t.Fatal(code)
			}
			break
		}
	}
	if failed := env.createAll(1); len(failed) != 0 {
		t.Error(failed)
	}
	runs("a free place", 30, 8)
}

// All nodes of a provider are switched off, while the gateways still take them for
// ready and prefer them: no create fails.
func TestAProviderGoesAway(t *testing.T) {
	env := sizedHA(t)
	gone := []poolNode{env.addPool("a1", "provider=a,kind=vm", 100), env.addPool("a2", "provider=a,kind=vm", 100)}
	stays := env.addPool("b1", "provider=b,kind=metal", 100)
	env.pools(proto.OwnerPools{Prefer: []proto.NodeLabels{vm}})
	if failed := env.createAll(10); len(failed) != 0 {
		t.Fatal(failed)
	}
	if n, _, _ := stays.use(); n != 0 {
		t.Fatalf("%d on b1", n)
	}
	for _, n := range gone {
		n.off()
	}
	begin := time.Now()
	if failed := env.createAll(20); len(failed) != 0 {
		t.Errorf("a create failed: %v", failed)
	}
	if took := time.Since(begin); took > 20*time.Second {
		t.Errorf("20 creates took %s", took)
	}
	if n, _, _ := stays.use(); n != 20 {
		t.Errorf("%d on b1", n)
	}
	for _, id := range []string{"a1", "a2"} {
		if n, err := env.a.Store.GetNode(t.Context(), id); err != nil || n.State != "ready" || time.Since(n.LastHeartbeat) > gateway.NodeTTL {
			t.Errorf("%s was known to be gone, which proves nothing: %+v %v", id, n, err)
		}
	}
}

// A whole provider is emptied while new sandboxes keep coming: they go to the other
// one, and so does all that was there, with its files.
func TestDrainAProvider(t *testing.T) {
	env := sizedHA(t)
	nodes := map[string]poolNode{}
	for id, labels := range map[string]string{"a1": "provider=a,kind=vm", "a2": "provider=a,kind=vm", "b1": "provider=b,kind=vm", "b2": "provider=b,kind=metal"} {
		nodes[id] = env.addPool(id, labels, 60)
	}
	provider := proto.NodeLabels{"provider": "a"}
	env.pools(proto.OwnerPools{Allow: []proto.NodeLabels{provider}})
	st := env.a.Store
	var ids []string
	for i := range 6 {
		var sb proto.Sandbox
		if code := env.apiA.do("POST", "/v1/sandboxes", map[string]any{"memory_mib": 1024}, &sb); code != http.StatusCreated {
			t.Fatal(code)
		}
		ids = append(ids, sb.ID)
		if res, err := env.apiA.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: fmt.Sprintf("echo %d > note", i)}); err != nil || res.ExitCode != 0 {
			t.Fatal(res, err)
		}
	}
	for _, id := range []string{"a1", "a2"} {
		if n, _, _ := nodes[id].use(); n != 3 {
			t.Fatalf("%d on %s", n, id)
		}
	}
	// From now on never on metal.
	env.pools(proto.OwnerPools{Allow: []proto.NodeLabels{vm}})

	var asked []string
	if _, err := gateway.AskDrainAll(t.Context(), st, provider, proto.DrainNodeRequest{TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	if failed := env.createAll(10); len(failed) != 0 {
		t.Errorf("a create failed during the drain: %v", failed)
	}
	waitFor(t, 60*time.Second, "all moves have an answer", func() bool {
		rs, err := st.ListMoves(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		asked = asked[:0]
		for _, r := range rs {
			switch {
			case r.State == store.MoveWaiting:
				return false
			case r.State != store.MoveDone || r.To != "b1":
				t.Fatalf("%+v", r)
			}
			asked = append(asked, r.SandboxID)
		}
		return true
	})
	if len(asked) != len(ids) {
		t.Errorf("%d moves for %d sandboxes", len(asked), len(ids))
	}
	for id, want := range map[string]int{"a1": 0, "a2": 0, "b1": 16, "b2": 0} {
		on, err := gateway.OnNode(t.Context(), st, id)
		if err != nil || len(on) != want {
			t.Errorf("%d on %s, %v, want %d", len(on), id, err, want)
		}
	}
	for i, id := range ids {
		if res, err := env.apiB.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "cat note"}); err != nil || res.Stdout != fmt.Sprintln(i) {
			t.Errorf("%s: %+v %v", id, res, err)
		}
	}
}
